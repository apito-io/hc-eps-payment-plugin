package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

type epsConfig struct {
	Username          string
	Password          string
	HashKey           string
	MerchantID        string
	StoreID           string
	Sandbox           bool
	Enabled           bool
	TransactionTypeID int
	AppReturnURL      string
}

type epsEndpoints struct {
	token, initialize, verify string
}

func (c epsConfig) endpoints() epsEndpoints {
	if c.Sandbox {
		return epsEndpoints{
			token:      "https://sandboxpgapi.eps.com.bd/v1/Auth/GetToken",
			initialize: "https://sandboxpgapi.eps.com.bd/v1/EPSEngine/InitializeEPS",
			verify:     "https://sandboxpgapi.eps.com.bd/v1/EPSEngine/CheckMerchantTransactionStatus",
		}
	}
	return epsEndpoints{
		token:      "https://pgapi.eps.com.bd/v1/Auth/GetToken",
		initialize: "https://pgapi.eps.com.bd/v1/EPSEngine/InitializeEPS",
		verify:     "https://pgapi.eps.com.bd/v1/EPSEngine/CheckMerchantTransactionStatus",
	}
}

func (c epsConfig) ready() error {
	if !c.Enabled {
		return fmt.Errorf("EPS is disabled for this project")
	}
	if c.Username == "" || c.Password == "" || c.HashKey == "" || c.MerchantID == "" || c.StoreID == "" {
		return fmt.Errorf("EPS credentials are not set")
	}
	return nil
}

type epsDoer interface {
	Do(req *http.Request) (*http.Response, error)
}

type epsClient struct {
	cfg   epsConfig
	http  epsDoer
	mu    sync.Mutex
	token string
	exp   time.Time
}

func newEPSClient(cfg epsConfig) *epsClient {
	return &epsClient{cfg: cfg, http: &http.Client{Timeout: 20 * time.Second}}
}

type epsInitResult struct {
	RedirectURL   string
	TransactionID string
}

type epsVerifyResult struct {
	Status                string
	Amount                float64
	Currency              string
	MerchantTransactionID string
	EPSTransactionID      string
	FinancialEntity       string
	TransactionDate       string
	ErrorMessage          string
}

func (c *epsClient) Initialize(ctx context.Context, args map[string]string) (epsInitResult, error) {
	if err := c.cfg.ready(); err != nil {
		return epsInitResult{}, err
	}
	merchantTxn := args["merchant_transaction_id"]
	amount, _ := parseAmount(args["total_amount"])
	if merchantTxn == "" || amount <= 0 || math.IsNaN(amount) || math.IsInf(amount, 0) {
		return epsInitResult{}, fmt.Errorf("EPS initialize failed")
	}
	name, email, phone, address, err := resolveEPSCustomer(c.cfg.Sandbox, args)
	if err != nil {
		return epsInitResult{}, err
	}
	token, err := c.tokenFor(ctx)
	if err != nil {
		return epsInitResult{}, err
	}
	// ProductList makes InitializeEPS return a generic 500, so keep the
	// customer block and leave the product list off.
	city := first(args["customer_city"], "Dhaka")
	state := first(args["customer_state"], "Dhaka")
	postcode := first(args["customer_postcode"], "1200")
	country := first(args["customer_country"], "BD")
	product := first(args["product_name"], "Plan")
	orderID := first(args["customer_order_id"], "ORD"+merchantTxn)
	body := map[string]interface{}{
		"merchantId":            c.cfg.MerchantID,
		"storeId":               c.cfg.StoreID,
		"CustomerOrderId":       orderID,
		"merchantTransactionId": merchantTxn,
		"transactionTypeId":     c.cfg.TransactionTypeID,
		"financialEntityId":     0,
		"transitionStatusId":    0,
		"totalAmount":           amount,
		"ipAddress":             first(args["ip_address"], "0.0.0.0"),
		"version":               "1",
		"successUrl":            args["success_url"],
		"failUrl":               args["fail_url"],
		"cancelUrl":             args["cancel_url"],
		"customerName":          name,
		"customerEmail":         email,
		"customerAddress":       address,
		"customerCity":          city,
		"customerState":         state,
		"customerPostcode":      postcode,
		"customerCountry":       country,
		"customerPhone":         phone,
		"productName":           product,
		"valueB":                orderID,
	}
	if valueA := strings.TrimSpace(args["value_a"]); valueA != "" {
		body["valueA"] = valueA
	}
	raw, err := c.postJSON(ctx, c.cfg.endpoints().initialize, body, token, epsHash(merchantTxn, c.cfg.HashKey))
	if err != nil {
		return epsInitResult{}, err
	}
	if msg := first(str(raw, "ErrorMessage"), str(raw, "errorMessage")); msg != "" {
		return epsInitResult{}, fmt.Errorf("EPS initialize failed: %s", msg)
	}
	redirect := first(str(raw, "RedirectURL"), str(raw, "redirectURL"), str(raw, "redirectUrl"))
	if redirect == "" {
		return epsInitResult{}, fmt.Errorf("EPS initialize failed: no redirect")
	}
	return epsInitResult{
		RedirectURL:   redirect,
		TransactionID: first(str(raw, "TransactionId"), str(raw, "transactionId")),
	}, nil
}

const epsVerifyAttempts = 3

// epsVerifyWait is the pause after a failed attempt. Attempt 1 waits 400ms, later attempts wait 1200ms.
var epsVerifyWait = func(failedAttempt int) time.Duration {
	if failedAttempt <= 1 {
		return 400 * time.Millisecond
	}
	return 1200 * time.Millisecond
}

type epsStatusError struct {
	HTTP      int
	EPSStatus string
	Reason    string
	Retry     bool
}

func (e *epsStatusError) Error() string {
	status := strings.TrimSpace(e.EPSStatus)
	if status == "" {
		status = "-"
	}
	return fmt.Sprintf("EPS status failed http=%d eps_status=%s", e.HTTP, status)
}

func (c *epsClient) Verify(ctx context.Context, merchantTxn string) (epsVerifyResult, error) {
	if err := c.cfg.ready(); err != nil {
		return epsVerifyResult{}, err
	}
	merchantTxn = strings.TrimSpace(merchantTxn)
	if merchantTxn == "" {
		return epsVerifyResult{}, &epsStatusError{Reason: "missing reference"}
	}
	var last error
	for attempt := 1; attempt <= epsVerifyAttempts; attempt++ {
		result, err := c.verifyOnce(ctx, merchantTxn)
		if err == nil {
			return result, nil
		}
		last = err
		httpStatus, epsStatus, reason, retry := classifyVerifyError(err)
		log.Printf("[eps] verify failed ref=%s attempt=%d http=%d eps_status=%s error=%s", merchantTxn, attempt, httpStatus, dashIfEmpty(epsStatus), reason)
		if !retry || attempt == epsVerifyAttempts {
			return epsVerifyResult{}, err
		}
		wait := epsVerifyWait(attempt)
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return epsVerifyResult{}, ctx.Err()
		case <-timer.C:
		}
	}
	if last == nil {
		last = &epsStatusError{Reason: "status check failed"}
	}
	return epsVerifyResult{}, last
}

func (c *epsClient) verifyOnce(ctx context.Context, merchantTxn string) (epsVerifyResult, error) {
	token, err := c.tokenFor(ctx)
	if err != nil {
		return epsVerifyResult{}, err
	}
	q := url.Values{}
	q.Set("merchantTransactionId", merchantTxn)
	endpoint := c.cfg.endpoints().verify + "?" + q.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return epsVerifyResult{}, &epsStatusError{Reason: "request"}
	}
	req.Header.Set("x-hash", epsHash(merchantTxn, c.cfg.HashKey))
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := c.http.Do(req)
	if err != nil {
		return epsVerifyResult{}, &epsStatusError{Reason: "network", Retry: true}
	}
	defer resp.Body.Close()
	rawBody, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode == http.StatusUnauthorized {
		c.mu.Lock()
		c.token = ""
		c.exp = time.Time{}
		c.mu.Unlock()
	}
	if resp.StatusCode >= 300 {
		return epsVerifyResult{}, &epsStatusError{HTTP: resp.StatusCode, Reason: "http status", Retry: true}
	}
	var payload map[string]interface{}
	if err := json.Unmarshal(rawBody, &payload); err != nil {
		return epsVerifyResult{}, &epsStatusError{HTTP: resp.StatusCode, Reason: "invalid json", Retry: true}
	}
	status := first(str(payload, "Status"), str(payload, "status"))
	msg := first(str(payload, "ErrorMessage"), str(payload, "errorMessage"))
	amount, _ := parseAmount(first(str(payload, "TotalAmount"), str(payload, "totalAmount")))
	result := epsVerifyResult{
		Status:                status,
		Amount:                amount,
		Currency:              first(str(payload, "Currency"), str(payload, "currency")),
		MerchantTransactionID: first(str(payload, "MerchantTransactionId"), str(payload, "merchantTransactionId"), merchantTxn),
		EPSTransactionID:      first(str(payload, "EPSTransactionId"), str(payload, "EpsTransactionId"), str(payload, "epsTransactionId")),
		FinancialEntity:       first(str(payload, "FinancialEntity"), str(payload, "financialEntity")),
		TransactionDate:       first(str(payload, "TransactionDate"), str(payload, "transactionDate")),
		ErrorMessage:          msg,
	}
	if clearEPSStatus(status) {
		return result, nil
	}
	if msg != "" {
		return epsVerifyResult{}, &epsStatusError{HTTP: resp.StatusCode, EPSStatus: status, Reason: "error message"}
	}
	if status != "" {
		return result, nil
	}
	return epsVerifyResult{}, &epsStatusError{HTTP: resp.StatusCode, Reason: "missing status"}
}

func classifyVerifyError(err error) (httpStatus int, epsStatus, reason string, retry bool) {
	var status *epsStatusError
	if errors.As(err, &status) && status != nil {
		reason = status.Reason
		if reason == "" {
			reason = "status check failed"
		}
		return status.HTTP, status.EPSStatus, reason, status.Retry
	}
	return 0, "", "status check failed", false
}

func clearEPSStatus(status string) bool {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "success", "successful", "failed", "fail", "failure", "pending":
		return true
	default:
		return false
	}
}

func dashIfEmpty(value string) string {
	value = strings.TrimSpace(value)
	if value == "" {
		return "-"
	}
	return value
}

func (c *epsClient) tokenFor(ctx context.Context) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.token != "" && time.Now().Before(c.exp) {
		return c.token, nil
	}
	body := map[string]interface{}{"userName": c.cfg.Username, "password": c.cfg.Password}
	raw, err := c.postJSON(ctx, c.cfg.endpoints().token, body, "", epsHash(c.cfg.Username, c.cfg.HashKey))
	if err != nil {
		return "", err
	}
	token := first(str(raw, "token"), str(raw, "Token"))
	if token == "" {
		return "", fmt.Errorf("EPS authentication failed")
	}
	c.token = token
	if exp := first(str(raw, "expireDate"), str(raw, "ExpireDate")); exp != "" {
		if parsed, err := time.Parse(time.RFC3339, exp); err == nil {
			c.exp = parsed.Add(-30 * time.Second)
		}
	}
	if c.exp.IsZero() {
		c.exp = time.Now().Add(10 * time.Minute)
	}
	return c.token, nil
}

func (c *epsClient) postJSON(ctx context.Context, endpoint string, body map[string]interface{}, bearer, hash string) (map[string]interface{}, error) {
	rawBody, _ := json.Marshal(body)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(rawBody))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("x-hash", hash)
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("EPS request failed")
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode >= 300 {
		return nil, fmt.Errorf("EPS request failed")
	}
	var payload map[string]interface{}
	if err := json.Unmarshal(raw, &payload); err != nil {
		return nil, fmt.Errorf("EPS request failed")
	}
	return payload, nil
}

func parseAmount(raw string) (float64, error) {
	return strconv.ParseFloat(strings.TrimSpace(raw), 64)
}

func str(m map[string]interface{}, key string) string {
	if m == nil {
		return ""
	}
	if v, ok := m[key]; ok {
		if s := scalarString(v); s != "" {
			return s
		}
	}
	for k, v := range m {
		if strings.EqualFold(strings.TrimSpace(k), key) {
			if s := scalarString(v); s != "" {
				return s
			}
		}
	}
	return ""
}

func scalarString(v interface{}) string {
	switch n := v.(type) {
	case string:
		return strings.TrimSpace(n)
	case float64:
		return strconv.FormatFloat(n, 'f', -1, 64)
	default:
		return ""
	}
}

func first(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

func resolveEPSCustomer(sandbox bool, args map[string]string) (name, email, phone, address string, err error) {
	name = strings.TrimSpace(args["customer_name"])
	email = strings.TrimSpace(args["customer_email"])
	phone = strings.TrimSpace(args["customer_phone"])
	address = strings.TrimSpace(args["customer_address"])
	if sandbox {
		// Empty customer fields make sandbox Success stick as Cancel.
		return first(name, "EPS Test"),
			first(email, "test@udbhabon.com"),
			first(phone, "01700000000"),
			first(address, "House 1, Road 1"),
			nil
	}
	if name == "" || email == "" || phone == "" || address == "" ||
		isDummyCustomerValue(name) || isDummyCustomerValue(email) ||
		isDummyCustomerValue(phone) || isDummyCustomerValue(address) {
		return "", "", "", "", fmt.Errorf("EPS initialize failed: customer name, email, phone, and address are required in production")
	}
	return name, email, phone, address, nil
}

func isDummyCustomerValue(v string) bool {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "eps test", "test user", "test@udbhabon.com", "test@example.com", "01700000000", "house 1, road 1":
		return true
	default:
		return false
	}
}
