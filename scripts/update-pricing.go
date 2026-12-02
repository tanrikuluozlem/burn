package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/feature/ec2/imds"
	"github.com/aws/aws-sdk-go-v2/service/pricing"
	"github.com/aws/aws-sdk-go-v2/service/pricing/types"
	burnpricing "github.com/tanrikuluozlem/burn/internal/pricing"
	"golang.org/x/time/rate"
	"gopkg.in/yaml.v3"
)

const (
	awsCatalogPath   = "internal/pricing/data/aws.yaml"
	azureCatalogPath = "internal/pricing/data/azure.yaml"
)

const awsPricingRPS = 3

const (
	azurePricingAPI = "https://prices.azure.com/api/retail/prices"
	// The Retail Prices API rejects a filter holding more than 17 armSkuName
	// clauses, so batches stay well below that.
	azureBatchSize = 10
	// The API throttles but publishes no limit, so this rate is empirical.
	azurePricingRPS  = 1
	azureMaxRetries  = 4
	azureRetryWait   = 2 * time.Second
	azureTimeout     = 30 * time.Second
	azureBodyPreview = 200
)

var errNoPrice = errors.New("no pricing found")

var awsRegions = []string{
	"us-east-1", "us-east-2", "us-west-1", "us-west-2",
	"eu-west-1", "eu-west-2", "eu-central-1", "eu-north-1",
	"ap-northeast-1", "ap-northeast-2", "ap-southeast-1", "ap-southeast-2",
	"ap-south-1", "sa-east-1", "ca-central-1",
}

var awsInstanceTypes = []string{
	"t3.nano", "t3.micro", "t3.small", "t3.medium", "t3.large", "t3.xlarge", "t3.2xlarge",
	"t3a.nano", "t3a.micro", "t3a.small", "t3a.medium", "t3a.large", "t3a.xlarge",
	"m5.large", "m5.xlarge", "m5.2xlarge", "m5.4xlarge",
	"m5a.large", "m5a.xlarge", "m5a.2xlarge",
	"m6i.large", "m6i.xlarge", "m6i.2xlarge",
	"c5.large", "c5.xlarge", "c5.2xlarge", "c5.4xlarge",
	"c5a.large", "c5a.xlarge", "c5a.2xlarge",
	"c6i.large", "c6i.xlarge", "c6i.2xlarge",
	"r5.large", "r5.xlarge", "r5.2xlarge",
	"r5a.large", "r5a.xlarge",
	"r6i.large", "r6i.xlarge",
}

var regionToLocation = map[string]string{
	"us-east-1":      "US East (N. Virginia)",
	"us-east-2":      "US East (Ohio)",
	"us-west-1":      "US West (N. California)",
	"us-west-2":      "US West (Oregon)",
	"eu-west-1":      "EU (Ireland)",
	"eu-west-2":      "EU (London)",
	"eu-central-1":   "EU (Frankfurt)",
	"eu-north-1":     "EU (Stockholm)",
	"ap-northeast-1": "Asia Pacific (Tokyo)",
	"ap-northeast-2": "Asia Pacific (Seoul)",
	"ap-southeast-1": "Asia Pacific (Singapore)",
	"ap-southeast-2": "Asia Pacific (Sydney)",
	"ap-south-1":     "Asia Pacific (Mumbai)",
	"sa-east-1":      "South America (Sao Paulo)",
	"ca-central-1":   "Canada (Central)",
}

func main() {
	if len(os.Args) < 2 {
		fmt.Println("Usage: go run update-pricing.go [aws|azure|gcp|all]")
		os.Exit(1)
	}

	target := os.Args[1]

	ctx, cancel := context.WithTimeout(context.Background(), refreshTimeout(target))
	defer cancel()

	var specs []catalogSpec
	switch target {
	case "aws":
		spec, err := awsSpec(ctx)
		if err != nil {
			fmt.Fprintf(os.Stderr, "AWS error: %v\n", err)
			os.Exit(1)
		}
		specs = []catalogSpec{spec}
	case "azure":
		specs = []catalogSpec{azureSpec(ctx)}
	case "all":
		spec, err := awsSpec(ctx)
		if err != nil {
			fmt.Fprintf(os.Stderr, "AWS error: %v\n", err)
			os.Exit(1)
		}
		specs = []catalogSpec{spec, azureSpec(ctx)}
		fmt.Println("GCP: manual update required (no public API)")
	default:
		fmt.Printf("Unknown target: %s\n", target)
		os.Exit(1)
	}

	if err := runRefresh(specs); err != nil {
		fmt.Fprintf(os.Stderr, "pricing refresh failed: %v\n", err)
		os.Exit(1)
	}
}

type catalogSpec struct {
	path      string
	cloudName string
	source    string
	unit      string
	regions   []string
	skus      []string
	batchSize int
	fetch     func(region string, skus []string) (map[string]float64, error)
}

func runRefresh(specs []catalogSpec) error {
	built := make([]map[string]map[string]float64, len(specs))
	for i, spec := range specs {
		prices, err := buildValidatedCatalog(spec)
		if err != nil {
			return fmt.Errorf("%s: %w", spec.cloudName, err)
		}
		built[i] = prices
	}

	for i, spec := range specs {
		if err := writeYAML(spec.path, built[i], spec.cloudName, spec.source); err != nil {
			return err
		}
	}
	return nil
}

func loadExistingCatalog(path string) (map[string]map[string]float64, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}

	var prices map[string]map[string]float64
	if err := yaml.Unmarshal(data, &prices); err != nil {
		return nil, err
	}
	if len(prices) == 0 {
		return nil, fmt.Errorf("no regions in catalog")
	}
	return prices, nil
}

func buildCatalog(spec catalogSpec, previous map[string]map[string]float64) (prices map[string]map[string]float64, blocking, absent []string) {
	prices = make(map[string]map[string]float64)

	size := max(spec.batchSize, 1)

	for _, region := range spec.regions {
		regionPrices := make(map[string]float64)
		for start := 0; start < len(spec.skus); start += size {
			batch := spec.skus[start:min(start+size, len(spec.skus))]

			fetched, err := spec.fetch(region, batch)
			for _, sku := range batch {
				price, ok := fetched[sku]
				reason := err
				if reason == nil && !ok {
					reason = errNoPrice
				}
				if reason != nil {
					msg := fmt.Sprintf("%s/%s: %v", region, sku, reason)
					if _, known := previous[region][sku]; known {
						blocking = append(blocking, msg)
					} else {
						absent = append(absent, msg)
					}
					continue
				}
				regionPrices[sku] = price
			}
		}
		if len(regionPrices) > 0 {
			prices[region] = regionPrices
			fmt.Printf("  %s: %d %s\n", region, len(regionPrices), spec.unit)
		}
	}
	return prices, blocking, absent
}

func validateContinuity(previous, generated map[string]map[string]float64) error {
	var missingRegions, missingKeys []string

	for region, skus := range previous {
		generatedRegion, ok := generated[region]
		if !ok {
			missingRegions = append(missingRegions, region)
			continue
		}
		for sku := range skus {
			if _, ok := generatedRegion[sku]; !ok {
				missingKeys = append(missingKeys, region+"/"+sku)
			}
		}
	}

	if len(missingRegions) == 0 && len(missingKeys) == 0 {
		return nil
	}

	sort.Strings(missingRegions)
	sort.Strings(missingKeys)

	var parts []string
	if len(missingRegions) > 0 {
		parts = append(parts, "missing regions: "+strings.Join(missingRegions, ", "))
	}
	if len(missingKeys) > 0 {
		parts = append(parts, "missing keys: "+strings.Join(missingKeys, ", "))
	}
	return fmt.Errorf("catalog incomplete: %s", strings.Join(parts, "; "))
}

func buildValidatedCatalog(spec catalogSpec) (map[string]map[string]float64, error) {
	previous, err := loadExistingCatalog(spec.path)
	if err != nil {
		return nil, fmt.Errorf("load existing catalog %s: %w", spec.path, err)
	}

	prices, blocking, absent := buildCatalog(spec, previous)

	for _, msg := range absent {
		fmt.Printf("  skip %s\n", msg)
	}

	if len(blocking) > 0 {
		sort.Strings(blocking)
		return nil, fmt.Errorf("could not refresh known prices: %s", strings.Join(blocking, "; "))
	}

	if err := validateContinuity(previous, prices); err != nil {
		return nil, err
	}
	return prices, nil
}

func awsSpec(ctx context.Context) (catalogSpec, error) {
	fmt.Println("Fetching AWS prices...")

	// Explicitly use environment credentials, skip EC2 IMDS
	cfg, err := config.LoadDefaultConfig(ctx,
		config.WithRegion("us-east-1"),
		config.WithEC2IMDSClientEnableState(imds.ClientDisabled),
		config.WithRetryMode(aws.RetryModeStandard),
		config.WithRetryMaxAttempts(5),
	)
	if err != nil {
		return catalogSpec{}, fmt.Errorf("aws config: %w", err)
	}

	client := pricing.NewFromConfig(cfg)
	limiter := rate.NewLimiter(awsPricingRPS, 1)

	regions := make([]string, 0, len(awsRegions))
	for _, region := range awsRegions {
		if _, ok := regionToLocation[region]; ok {
			regions = append(regions, region)
		}
	}

	return catalogSpec{
		path:      awsCatalogPath,
		cloudName: "AWS EC2",
		source:    "https://aws.amazon.com/ec2/pricing/on-demand/",
		unit:      "instances",
		regions:   regions,
		skus:      awsInstanceTypes,
		// The Pricing API answers one instance type per query.
		batchSize: 1,
		fetch: func(region string, instanceTypes []string) (map[string]float64, error) {
			prices := make(map[string]float64, len(instanceTypes))
			for _, instanceType := range instanceTypes {
				if err := limiter.Wait(ctx); err != nil {
					return nil, err
				}
				price, err := getAWSPrice(ctx, client, instanceType, regionToLocation[region])
				if err != nil {
					return nil, err
				}
				prices[instanceType] = price
			}
			return prices, nil
		},
	}, nil
}

func getAWSPrice(ctx context.Context, client *pricing.Client, instanceType, location string) (float64, error) {
	input := &pricing.GetProductsInput{
		ServiceCode: aws.String("AmazonEC2"),
		Filters: []types.Filter{
			{Type: types.FilterTypeTermMatch, Field: aws.String("instanceType"), Value: aws.String(instanceType)},
			{Type: types.FilterTypeTermMatch, Field: aws.String("location"), Value: aws.String(location)},
			{Type: types.FilterTypeTermMatch, Field: aws.String("operatingSystem"), Value: aws.String("Linux")},
			{Type: types.FilterTypeTermMatch, Field: aws.String("tenancy"), Value: aws.String("Shared")},
			{Type: types.FilterTypeTermMatch, Field: aws.String("preInstalledSw"), Value: aws.String("NA")},
			{Type: types.FilterTypeTermMatch, Field: aws.String("capacitystatus"), Value: aws.String("Used")},
			// CRITICAL: Filter down to On-Demand records only
			{Type: types.FilterTypeTermMatch, Field: aws.String("termType"), Value: aws.String("OnDemand")},
		},
		// Increase this slightly just in case, though 1 is fine if termType is specific
		MaxResults: aws.Int32(1),
	}

	result, err := client.GetProducts(ctx, input)
	if err != nil {
		return 0, err
	}
	if len(result.PriceList) == 0 {
		return 0, fmt.Errorf("no pricing found")
	}

	return parseAWSPriceJSON(result.PriceList[0])
}

func parseAWSPriceJSON(priceJSON string) (float64, error) {
	var data struct {
		Terms struct {
			OnDemand map[string]struct {
				PriceDimensions map[string]struct {
					PricePerUnit struct {
						USD string `json:"USD"`
					} `json:"pricePerUnit"`
					Description string `json:"description"`
				} `json:"priceDimensions"`
			} `json:"OnDemand"`
		} `json:"terms"`
	}

	if err := json.Unmarshal([]byte(priceJSON), &data); err != nil {
		return 0, err
	}

	// Loop through the On-Demand offers (usually just one per product payload)
	for _, offer := range data.Terms.OnDemand {
		for _, dim := range offer.PriceDimensions {
			// CRITICAL: Ensure we are pulling the standard hourly rate dimension, 
			// ignoring any alternative dimensions like data transfer or special fees.
			if dim.PricePerUnit.USD != "" && strings.Contains(strings.ToLower(dim.Description), "per hour") {
				var price float64
				_, err := fmt.Sscanf(dim.PricePerUnit.USD, "%f", &price)
				if err != nil {
					return 0, err
				}
				return price, nil
			}
		}
	}
	return 0, fmt.Errorf("no USD hourly price found")
}

var azureRegions = []string{
	"eastus", "eastus2", "westus", "westus2",
	"northeurope", "westeurope", "uksouth", "germanywestcentral",
	"southeastasia", "japaneast", "australiaeast",
}

var azureVMSizes = []string{
	"Standard_B1s", "Standard_B1ms", "Standard_B2s", "Standard_B2ms", "Standard_B4ms",
	"Standard_D2s_v3", "Standard_D4s_v3", "Standard_D8s_v3",
	"Standard_D2s_v4", "Standard_D4s_v4",
	"Standard_D2s_v5", "Standard_D4s_v5", "Standard_D8s_v5",
	"Standard_D2as_v4", "Standard_D4as_v4",
	"Standard_D2as_v5", "Standard_D4as_v5",
	"Standard_E2s_v3", "Standard_E4s_v3", "Standard_E8s_v3",
	"Standard_E2s_v4", "Standard_E4s_v4",
	"Standard_E2s_v5", "Standard_E4s_v5",
	"Standard_F2s_v2", "Standard_F4s_v2", "Standard_F8s_v2",
}

// Azure's throttle backoff needs more of the job budget than the AWS run.
func refreshTimeout(target string) time.Duration {
	if target == "azure" {
		return 12 * time.Minute
	}
	return 10 * time.Minute
}

func azureSpec(ctx context.Context) catalogSpec {
	fmt.Println("Fetching Azure prices...")

	client := newAzureClient()

	return catalogSpec{
		path:      azureCatalogPath,
		cloudName: "Azure VM",
		source:    "https://azure.microsoft.com/pricing/details/virtual-machines/linux/",
		unit:      "VM sizes",
		regions:   azureRegions,
		skus:      azureVMSizes,
		batchSize: azureBatchSize,
		fetch: func(region string, vmSizes []string) (map[string]float64, error) {
			return client.prices(ctx, region, vmSizes)
		},
	}
}

type azureClient struct {
	http       *http.Client
	baseURL    string
	maxRetries int
	retryWait  time.Duration
	limiter    *rate.Limiter
}

func newAzureClient() *azureClient {
	return &azureClient{
		http:       &http.Client{Timeout: azureTimeout},
		baseURL:    azurePricingAPI,
		maxRetries: azureMaxRetries,
		retryWait:  azureRetryWait,
		limiter:    rate.NewLimiter(azurePricingRPS, 1),
	}
}

func (c *azureClient) prices(ctx context.Context, region string, vmSizes []string) (map[string]float64, error) {
	items, err := c.items(ctx, region, vmSizes)
	if err != nil {
		return nil, err
	}

	prices := make(map[string]float64, len(vmSizes))
	for _, vmSize := range vmSizes {
		group, ok := items[vmSize]
		if !ok {
			continue
		}
		price, err := burnpricing.SelectAzureVMPrice(group, false)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", vmSize, err)
		}
		prices[vmSize] = price
	}
	return prices, nil
}

func (c *azureClient) items(ctx context.Context, region string, vmSizes []string) (map[string][]burnpricing.AzurePriceItem, error) {
	clauses := make([]string, len(vmSizes))
	for i, vmSize := range vmSizes {
		clauses[i] = fmt.Sprintf("armSkuName eq '%s'", vmSize)
	}
	filter := fmt.Sprintf(
		"serviceName eq 'Virtual Machines' and armRegionName eq '%s' and priceType eq 'Consumption' and (%s)",
		region, strings.Join(clauses, " or "),
	)

	items := make(map[string][]burnpricing.AzurePriceItem)
	next := c.baseURL + "?$filter=" + url.QueryEscape(filter)

	for next != "" {
		page, err := c.page(ctx, next)
		if err != nil {
			return nil, err
		}
		for _, item := range page.Items {
			items[item.ArmSkuName] = append(items[item.ArmSkuName], item)
		}
		next = page.NextPageLink
	}
	return items, nil
}

type azurePage struct {
	Items        []burnpricing.AzurePriceItem `json:"Items"`
	NextPageLink string                       `json:"NextPageLink"`
}

func (c *azureClient) page(ctx context.Context, pageURL string) (azurePage, error) {
	for attempt := 0; ; attempt++ {
		page, retryIn, err := c.request(ctx, pageURL)
		if err == nil {
			return page, nil
		}
		if retryIn == noRetry || attempt == c.maxRetries {
			return azurePage{}, err
		}
		// Never retry sooner than the server asked.
		if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) < retryIn {
			return azurePage{}, fmt.Errorf("%w (retry after %s exceeds the remaining budget)", err, retryIn)
		}

		fmt.Printf("  %v; retrying in %s (attempt %d/%d)\n", err, retryIn, attempt+1, c.maxRetries)
		select {
		case <-ctx.Done():
			return azurePage{}, ctx.Err()
		case <-time.After(retryIn):
		}
	}
}

// request reports the delay the server asked for, or noRetry when another
// attempt is pointless.
func (c *azureClient) request(ctx context.Context, pageURL string) (azurePage, time.Duration, error) {
	// Paces retries and page follows too.
	if err := c.limiter.Wait(ctx); err != nil {
		return azurePage{}, noRetry, err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, pageURL, nil)
	if err != nil {
		return azurePage{}, noRetry, err
	}

	resp, err := c.http.Do(req)
	if err != nil {
		return azurePage{}, noRetry, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, azureBodyPreview))
		err := fmt.Errorf("http %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
		if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500 {
			return azurePage{}, c.retryDelay(resp.Header), err
		}
		return azurePage{}, noRetry, err
	}

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return azurePage{}, noRetry, err
	}

	var page azurePage
	if err := json.Unmarshal(body, &page); err != nil {
		return azurePage{}, noRetry, fmt.Errorf("%w (body: %.*s)", err, azureBodyPreview, body)
	}
	return page, noRetry, nil
}

const (
	// noRetry keeps "do not retry" distinct from a zero delay, which a date
	// already in the past is.
	noRetry = time.Duration(-1)
	// Beyond this a Duration overflows.
	maxRetryAfterSeconds = math.MaxInt64 / int64(time.Second)
)

// retryDelay reads the delay the server asked for. An unrepresentable delay
// returns noRetry: any wait we could manage would be shorter than instructed.
func (c *azureClient) retryDelay(h http.Header) time.Duration {
	for _, name := range []string{"x-ms-ratelimit-retailprices-retry-after", "Retry-After"} {
		value := h.Get(name)
		if value == "" {
			continue
		}

		secs, err := strconv.Atoi(value)
		if errors.Is(err, strconv.ErrRange) && secs > 0 {
			return noRetry
		}
		if err == nil {
			if secs < 0 {
				continue
			}
			if int64(secs) > maxRetryAfterSeconds {
				return noRetry
			}
			return time.Duration(secs) * time.Second
		}
		if at, err := http.ParseTime(value); err == nil {
			return max(time.Until(at), 0)
		}
	}
	return c.retryWait
}

func writeYAML(path string, prices map[string]map[string]float64, cloudName, source string) error {
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	defer f.Close()

	fmt.Fprintf(f, "# %s Instance Pricing (Linux, On-Demand)\n", cloudName)
	fmt.Fprintf(f, "# Source: %s\n", source)
	fmt.Fprintf(f, "# Auto-generated: %s\n", time.Now().UTC().Format("2006-01-02"))
	fmt.Fprintf(f, "# DO NOT EDIT MANUALLY - run 'go run scripts/update-pricing.go %s'\n\n", strings.ToLower(strings.Split(cloudName, " ")[0]))

	// Sort regions
	regions := make([]string, 0, len(prices))
	for r := range prices {
		regions = append(regions, r)
	}
	sort.Strings(regions)

	for _, region := range regions {
		instances := prices[region]

		// Sort instance types
		types := make([]string, 0, len(instances))
		for t := range instances {
			types = append(types, t)
		}
		sort.Strings(types)

		data := make(map[string]float64)
		for _, t := range types {
			data[t] = instances[t]
		}

		regionData := map[string]map[string]float64{region: data}
		out, err := yaml.Marshal(regionData)
		if err != nil {
			return err
		}
		f.Write(out)
		f.WriteString("\n")
	}

	fmt.Printf("Written: %s\n", path)
	return nil
}
