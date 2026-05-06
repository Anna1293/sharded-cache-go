package main

import (
	"context"
	"encoding/csv"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"golang.org/x/net/html"
)

type Product struct {
	Category  string  `json:"category"`
	Name      string  `json:"name"`
	Price     float64 `json:"price"`
	URL       string  `json:"url"`
	ScrapedAt string  `json:"scraped_at"`
}

type Parser struct {
	client  *http.Client
	storeID string
	address string
}

func main() {
	var (
		categoriesFlag = flag.String("categories", "", "Comma-separated category URLs")
		storeID        = flag.String("store-id", "", "Store ID or delivery zone identifier")
		address        = flag.String("address", "", "Delivery address text")
		proxyFlag      = flag.String("proxy", "", "Proxy URL (example: http://user:pass@host:port)")
		proxyListPath  = flag.String("proxy-list", "", "Path to text file with proxy URLs (one per line)")
		checkProxy     = flag.Bool("check-proxy", false, "Check proxy availability before parsing")
		checkProxyOnly = flag.Bool("check-proxy-only", false, "Only check proxy and exit")
		checkTimeout   = flag.Int("proxy-check-timeout-sec", 20, "Timeout for one proxy check request")
		checkRetries   = flag.Int("proxy-check-retries", 3, "How many proxy check attempts to do")
		outJSON        = flag.String("out-json", "products.json", "Output JSON file")
		outCSV         = flag.String("out-csv", "products.csv", "Output CSV file")
		timeoutSec     = flag.Int("timeout-sec", 25, "HTTP timeout in seconds")
	)
	flag.Parse()

	if !*checkProxyOnly && strings.TrimSpace(*categoriesFlag) == "" {
		log.Fatal("categories are required: --categories \"https://site/cat1,https://site/cat2\"")
	}

	proxyURL := strings.TrimSpace(*proxyFlag)
	if proxyURL == "" {
		proxyURL = strings.TrimSpace(os.Getenv("PROXY_URL"))
	}

	proxyCandidates := make([]string, 0, 8)
	if proxyURL != "" {
		proxyCandidates = append(proxyCandidates, proxyURL)
	}
	if strings.TrimSpace(*proxyListPath) != "" {
		fromFile, err := readProxyList(*proxyListPath)
		if err != nil {
			log.Fatalf("failed to read --proxy-list: %v", err)
		}
		proxyCandidates = append(proxyCandidates, fromFile...)
	}
	if len(proxyCandidates) == 0 {
		log.Fatal("proxy is required: use --proxy, PROXY_URL or --proxy-list")
	}

	needCheck := *checkProxy || *checkProxyOnly || len(proxyCandidates) > 1
	var (
		client       *http.Client
		selectedProxy string
		lastErr      error
	)
	for _, candidate := range proxyCandidates {
		if err := validateProxyURL(candidate); err != nil {
			lastErr = err
			log.Printf("skip invalid proxy %q: %v", candidate, err)
			continue
		}

		candidateClient, err := newHTTPClient(candidate, time.Duration(*timeoutSec)*time.Second)
		if err != nil {
			lastErr = err
			log.Printf("skip proxy %q: %v", candidate, err)
			continue
		}

		if needCheck {
			if err = checkProxyAvailability(candidateClient, time.Duration(*checkTimeout)*time.Second, *checkRetries); err != nil {
				lastErr = err
				log.Printf("proxy unavailable %s: %s", maskProxy(candidate), humanizeNetworkError(err))
				continue
			}
		}

		client = candidateClient
		selectedProxy = candidate
		break
	}
	if client == nil {
		if lastErr != nil {
			log.Fatalf("no working proxy found: %s", humanizeNetworkError(lastErr))
		}
		log.Fatal("no working proxy found")
	}
	log.Printf("using proxy: %s", maskProxy(selectedProxy))
	if (*checkProxy || *checkProxyOnly) && needCheck {
		log.Println("proxy check: OK")
	}
	if *checkProxyOnly {
		return
	}

	parser := &Parser{
		client:  client,
		storeID: strings.TrimSpace(*storeID),
		address: strings.TrimSpace(*address),
	}

	categories := splitCategories(*categoriesFlag)
	products := make([]Product, 0, 128)
	ctx := context.Background()
	for _, categoryURL := range categories {
		log.Printf("parsing category: %s", categoryURL)

		items, parseErr := parser.ParseCategory(ctx, categoryURL)
		if parseErr != nil {
			log.Printf("category failed: %s: %v", categoryURL, parseErr)
			continue
		}

		products = append(products, items...)
		log.Printf("category done: %s (%d products)", categoryURL, len(items))
	}

	if len(products) == 0 {
		log.Fatal("no products parsed")
	}

	if err := writeJSON(*outJSON, products); err != nil {
		log.Fatalf("failed to write json: %v", err)
	}
	if err := writeCSV(*outCSV, products); err != nil {
		log.Fatalf("failed to write csv: %v", err)
	}

	log.Printf("done: %d products saved to %s and %s", len(products), *outJSON, *outCSV)
}

func newHTTPClient(proxyRaw string, timeout time.Duration) (*http.Client, error) {
	proxyParsed, err := url.Parse(proxyRaw)
	if err != nil {
		return nil, fmt.Errorf("invalid proxy URL: %w", err)
	}

	transport := &http.Transport{
		Proxy: http.ProxyURL(proxyParsed),
	}

	return &http.Client{
		Transport: transport,
		Timeout:   timeout,
	}, nil
}

func validateProxyURL(proxyRaw string) error {
	if strings.Contains(proxyRaw, "host:port") || strings.Contains(proxyRaw, ":port") {
		return errors.New("you passed a template URL. Replace host and port with real values, for example: http://127.0.0.1:8080")
	}

	proxyParsed, err := url.Parse(proxyRaw)
	if err != nil {
		return fmt.Errorf("URL parse error: %w", err)
	}

	if proxyParsed.Scheme != "http" && proxyParsed.Scheme != "https" {
		return errors.New("scheme must be http or https")
	}
	if proxyParsed.Host == "" {
		return errors.New("host is empty")
	}

	host := proxyParsed.Hostname()
	if host == "" {
		return errors.New("hostname is empty")
	}

	port := proxyParsed.Port()
	if port == "" {
		return errors.New("port is required (example: :8080)")
	}
	if _, err = strconv.Atoi(port); err != nil {
		return errors.New("port must be a number")
	}

	return nil
}

func checkProxyAvailability(client *http.Client, perRequestTimeout time.Duration, retries int) error {
	if perRequestTimeout <= 0 {
		perRequestTimeout = 20 * time.Second
	}
	if retries <= 0 {
		retries = 1
	}

	testURLs := []string{
		"https://httpbin.org/ip",
		"https://api.ipify.org?format=json",
		"https://ifconfig.me/ip",
	}

	var lastErr error
	for attempt := 1; attempt <= retries; attempt++ {
		for _, testURL := range testURLs {
			ctx, cancel := context.WithTimeout(context.Background(), perRequestTimeout)
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, testURL, nil)
			if err != nil {
				cancel()
				return err
			}
			req.Header.Set("User-Agent", "pricewatch-parser/1.0")

			resp, err := client.Do(req)
			cancel()
			if err != nil {
				lastErr = fmt.Errorf("attempt %d/%d, url %s: %w", attempt, retries, testURL, err)
				continue
			}
			defer resp.Body.Close()

			if resp.StatusCode == http.StatusProxyAuthRequired {
				return fmt.Errorf("proxy auth required (status %d): check proxy login/password", resp.StatusCode)
			}
			if resp.StatusCode >= 200 && resp.StatusCode < 300 {
				return nil
			}

			lastErr = fmt.Errorf("attempt %d/%d, url %s: status %d", attempt, retries, testURL, resp.StatusCode)
		}
	}

	if lastErr == nil {
		return errors.New("proxy check failed for unknown reason")
	}
	return lastErr
}

func humanizeNetworkError(err error) string {
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return "timeout: proxy does not respond in time"
	}

	msg := strings.ToLower(err.Error())
	switch {
	case strings.Contains(msg, "proxyconnect"):
		return "cannot connect to proxy: check ip/port or proxy availability"
	case strings.Contains(msg, "connection refused"):
		return "connection refused: proxy server rejects connection or port is closed"
	case strings.Contains(msg, "no such host"):
		return "dns error: proxy host was not found"
	case strings.Contains(msg, "407"):
		return "proxy authentication failed (407): check login/password"
	case strings.Contains(msg, "tls"):
		return "tls/https handshake error: proxy may not support this protocol"
	default:
		return err.Error()
	}
}

func readProxyList(path string) ([]string, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}

	lines := strings.Split(string(b), "\n")
	out := make([]string, 0, len(lines))
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		out = append(out, line)
	}
	if len(out) == 0 {
		return nil, errors.New("proxy list is empty")
	}
	return out, nil
}

func maskProxy(proxyRaw string) string {
	parsed, err := url.Parse(proxyRaw)
	if err != nil {
		return proxyRaw
	}
	if parsed.User != nil {
		username := parsed.User.Username()
		if username != "" {
			parsed.User = url.UserPassword(username, "***")
		} else {
			parsed.User = url.User("***")
		}
	}
	return parsed.String()
}

func splitCategories(raw string) []string {
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p != "" {
			out = append(out, p)
		}
	}
	return out
}

func (p *Parser) ParseCategory(ctx context.Context, categoryURL string) ([]Product, error) {
	htmlText, err := p.fetchHTML(ctx, categoryURL)
	if err != nil {
		return nil, err
	}

	items, err := extractFromLDJSON(htmlText, categoryURL)
	if err != nil {
		return nil, err
	}

	// Simple deduplication because product blocks can be repeated on the page.
	seen := make(map[string]struct{}, len(items))
	out := make([]Product, 0, len(items))
	for _, item := range items {
		key := item.Name + "|" + item.URL
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, item)
	}
	return out, nil
}

func (p *Parser) fetchHTML(ctx context.Context, categoryURL string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, categoryURL, nil)
	if err != nil {
		return "", err
	}

	req.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/124.0.0.0 Safari/537.36")
	req.Header.Set("Accept", "text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8")
	if p.storeID != "" {
		req.Header.Set("X-Store-Id", p.storeID)
	}
	if p.address != "" {
		req.Header.Set("X-Delivery-Address", p.address)
	}

	if p.storeID != "" || p.address != "" {
		values := make(url.Values)
		if p.storeID != "" {
			values.Set("store", p.storeID)
		}
		if p.address != "" {
			values.Set("address", p.address)
		}
		req.Header.Set("Cookie", values.Encode())
	}

	resp, err := p.client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("unexpected status %d", resp.StatusCode)
	}

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", err
	}
	return string(body), nil
}

func extractFromLDJSON(htmlText string, categoryURL string) ([]Product, error) {
	doc, err := html.Parse(strings.NewReader(htmlText))
	if err != nil {
		return nil, err
	}

	scripts := collectLDJSONScripts(doc)
	if len(scripts) == 0 {
		return nil, errors.New("no ld+json blocks found on page")
	}

	result := make([]Product, 0, 64)
	for _, scriptContent := range scripts {
		var payload any
		if err := json.Unmarshal([]byte(scriptContent), &payload); err != nil {
			continue
		}
		collectProducts(payload, categoryURL, &result)
	}

	if len(result) == 0 {
		return nil, errors.New("no products parsed from ld+json")
	}
	return result, nil
}

func collectLDJSONScripts(root *html.Node) []string {
	var out []string
	var walk func(*html.Node)
	walk = func(n *html.Node) {
		if n.Type == html.ElementNode && n.Data == "script" {
			isLDJSON := false
			for _, attr := range n.Attr {
				if attr.Key == "type" && strings.Contains(attr.Val, "ld+json") {
					isLDJSON = true
					break
				}
			}
			if isLDJSON && n.FirstChild != nil {
				out = append(out, n.FirstChild.Data)
			}
		}

		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(root)
	return out
}

func collectProducts(node any, categoryURL string, out *[]Product) {
	switch typed := node.(type) {
	case map[string]any:
		if isProductType(typed["@type"]) {
			product := makeProductFromLDJSON(typed, categoryURL)
			if product.Name != "" && product.Price > 0 {
				*out = append(*out, product)
			}
		}
		for _, v := range typed {
			collectProducts(v, categoryURL, out)
		}
	case []any:
		for _, elem := range typed {
			collectProducts(elem, categoryURL, out)
		}
	}
}

func isProductType(raw any) bool {
	switch v := raw.(type) {
	case string:
		return strings.EqualFold(v, "Product")
	case []any:
		for _, item := range v {
			if s, ok := item.(string); ok && strings.EqualFold(s, "Product") {
				return true
			}
		}
	}
	return false
}

func makeProductFromLDJSON(obj map[string]any, categoryURL string) Product {
	name, _ := obj["name"].(string)
	productURL, _ := obj["url"].(string)
	if productURL == "" {
		productURL = categoryURL
	}

	price := parsePrice(obj["offers"])
	if price <= 0 {
		price = parsePrice(obj["price"])
	}

	return Product{
		Category:  categoryURL,
		Name:      strings.TrimSpace(name),
		Price:     price,
		URL:       strings.TrimSpace(productURL),
		ScrapedAt: time.Now().Format(time.RFC3339),
	}
}

func parsePrice(v any) float64 {
	switch typed := v.(type) {
	case map[string]any:
		if val, ok := typed["price"]; ok {
			return parsePrice(val)
		}
		if val, ok := typed["lowPrice"]; ok {
			return parsePrice(val)
		}
	case []any:
		for _, item := range typed {
			if p := parsePrice(item); p > 0 {
				return p
			}
		}
	case float64:
		return typed
	case string:
		normalized := strings.ReplaceAll(typed, ",", ".")
		re := regexp.MustCompile(`[\d.]+`)
		num := re.FindString(normalized)
		if num == "" {
			return 0
		}
		p, err := strconv.ParseFloat(num, 64)
		if err == nil {
			return p
		}
	}
	return 0
}

func writeJSON(path string, data []Product) error {
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	defer f.Close()

	enc := json.NewEncoder(f)
	enc.SetIndent("", "  ")
	return enc.Encode(data)
}

func writeCSV(path string, data []Product) error {
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	defer f.Close()

	w := csv.NewWriter(f)
	defer w.Flush()

	if err := w.Write([]string{"category", "name", "price", "url", "scraped_at"}); err != nil {
		return err
	}

	for _, item := range data {
		row := []string{
			item.Category,
			item.Name,
			fmt.Sprintf("%.2f", item.Price),
			item.URL,
			item.ScrapedAt,
		}
		if err := w.Write(row); err != nil {
			return err
		}
	}
	return nil
}
