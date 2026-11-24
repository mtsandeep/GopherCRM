// seed-demo populates a fresh install with demo data by replaying a JSON
// request script against the running API: log in as the seeded admin, then
// create the entities in file order. It exits 0 without touching anything
// when customers already exist, so it is safe to run on every start.
package main

import (
	"bytes"
	"crypto/tls"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"strings"
	"time"
)

// One step of the seed script: an HTTP request against the API. `key` names
// the created record so later steps can reference its id as "{key}".
type request struct {
	Key    string          `json:"key"`
	Method string          `json:"method"`
	Path   string          `json:"path"`
	Body   json.RawMessage `json:"body"`
}

type script struct {
	Requests []request `json:"requests"`
}

type loginResponse struct {
	Data struct {
		Token string `json:"token"`
	} `json:"data"`
}

type totalResponse struct {
	Data struct {
		Total int `json:"total"`
	} `json:"data"`
}

type createResponse struct {
	Data struct {
		ID uint `json:"id"`
	} `json:"data"`
}

func main() {
	if err := run(); err != nil {
		log.Fatal(err)
	}
}

func run() error {
	api := flag.String("api", env("SEED_API", "http://backend:8080"), "API base URL")
	email := flag.String("email", env("SEED_EMAIL", ""), "login email (required)")
	password := flag.String("password", env("SEED_PASSWORD", ""), "login password (required)")
	file := flag.String("file", env("SEED_FILE", "/seed/demo-data.json"), "seed script to replay")
	insecure := flag.Bool("insecure", false, "accept self-signed TLS (e.g. behind a local Caddy)")
	flag.Parse()

	if *email == "" || *password == "" {
		return fmt.Errorf("-email/-password (or SEED_EMAIL/SEED_PASSWORD) are required")
	}

	client := &http.Client{Timeout: 30 * time.Second}
	if *insecure {
		client.Transport = &http.Transport{
			TLSClientConfig: &tls.Config{InsecureSkipVerify: true}, //nolint:gosec // opt-in flag for local demo TLS
		}
	}

	raw, err := os.ReadFile(*file)
	if err != nil {
		return fmt.Errorf("read seed script: %w", err)
	}
	var s script
	if err := json.Unmarshal(raw, &s); err != nil {
		return fmt.Errorf("parse seed script %s: %w", *file, err)
	}

	token, err := login(client, *api, *email, *password)
	if err != nil {
		return err
	}

	total, err := apiTotal(client, *api, token, "/api/v1/customers")
	if err != nil {
		return err
	}
	if total > 0 {
		fmt.Printf("seed: %d customer(s) already present — nothing to do\n", total)
		return nil
	}

	ids := map[string]uint{}
	// "{me}" resolves to the login's own user id, for owner/assignment fields.
	me, err := apiMyID(client, *api, token)
	if err != nil {
		return err
	}
	ids["me"] = me
	created, skipped := 0, 0
	for _, r := range s.Requests {
		path := r.Path
		for key, id := range ids {
			path = replaceKey(path, key, id)
		}
		body := r.Body
		for key, id := range ids {
			// A string value exactly "{key}" becomes the bare id, so integer
			// fields accept it: "customer_id": "{cust-acme}" → 3.
			body = bytes.ReplaceAll(body, []byte(`"`+keyPlaceholder(key)+`"`), []byte(fmt.Sprint(id)))
		}

		status, respBody, err := sendWithRetry(client, *api, token, r.Method, path, body)
		if err != nil {
			return fmt.Errorf("%s %s: %w", r.Method, path, err)
		}
		switch {
		case status >= 200 && status < 300:
			created++
			if r.Key != "" {
				var cr createResponse
				if err := json.Unmarshal(respBody, &cr); err == nil && cr.Data.ID != 0 {
					ids[r.Key] = cr.Data.ID
				} else {
					return fmt.Errorf("%s %s (key %q): response carries no data.id: %.200s", r.Method, path, r.Key, respBody)
				}
			}
			fmt.Printf("seed: %s %s ✓\n", r.Method, path)
		case status == http.StatusConflict:
			// A duplicate means a previous partial run already created it.
			skipped++
			fmt.Printf("seed: %s %s — already exists, skipped\n", r.Method, path)
		default:
			return fmt.Errorf("%s %s: %d: %.300s", r.Method, path, status, respBody)
		}
	}
	fmt.Printf("seed: done — %d request(s) applied, %d skipped\n", created, skipped)
	return nil
}

func env(name, fallback string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return fallback
}

func keyPlaceholder(key string) string { return "{" + key + "}" }

func replaceKey(s, key string, id uint) string {
	return strings.ReplaceAll(s, keyPlaceholder(key), fmt.Sprint(id))
}

func login(client *http.Client, api, email, password string) (string, error) {
	body, _ := json.Marshal(map[string]string{"email": email, "password": password})
	status, respBody, err := send(client, api, "", http.MethodPost, "/api/v1/auth/login", body)
	if err != nil || status != 200 {
		return "", fmt.Errorf("login: %v: %.200s", err, respBody)
	}
	var lr loginResponse
	if err := json.Unmarshal(respBody, &lr); err != nil || lr.Data.Token == "" {
		return "", fmt.Errorf("login: no token in response: %.200s", respBody)
	}
	return lr.Data.Token, nil
}

// apiMyID reads the login's own user id (GET /users/me → data.id).
func apiMyID(client *http.Client, api, token string) (uint, error) {
	status, respBody, err := send(client, api, token, http.MethodGet, "/api/v1/users/me", nil)
	if err != nil || status != 200 {
		return 0, fmt.Errorf("GET /api/v1/users/me: %v: %.200s", err, respBody)
	}
	var cr createResponse
	if err := json.Unmarshal(respBody, &cr); err != nil || cr.Data.ID == 0 {
		return 0, fmt.Errorf("GET /api/v1/users/me: no data.id: %.200s", respBody)
	}
	return cr.Data.ID, nil
}

func apiTotal(client *http.Client, api, token, path string) (int, error) {
	status, respBody, err := send(client, api, token, http.MethodGet, path, nil)
	if err != nil || status != 200 {
		return 0, fmt.Errorf("GET %s: %v: %.200s", path, err, respBody)
	}
	var tr totalResponse
	if err := json.Unmarshal(respBody, &tr); err != nil {
		return 0, fmt.Errorf("GET %s: %w", path, err)
	}
	return tr.Data.Total, nil
}

// sendWithRetry sleeps through the API's rate limiter: a 429 carries
// error.details.retry_after (e.g. "60s"); honor it, capped, and try again.
func sendWithRetry(client *http.Client, api, token, method, path string, body []byte) (int, []byte, error) {
	for attempt := 0; ; attempt++ {
		status, respBody, err := send(client, api, token, method, path, body)
		if err != nil || status != http.StatusTooManyRequests || attempt >= 5 {
			return status, respBody, err
		}
		var limited struct {
			Error struct {
				Details struct {
					RetryAfter string `json:"retry_after"`
				} `json:"details"`
			} `json:"error"`
		}
		wait := 65 * time.Second
		if json.Unmarshal(respBody, &limited) == nil && limited.Error.Details.RetryAfter != "" {
			if d, err := time.ParseDuration(limited.Error.Details.RetryAfter); err == nil {
				wait = d + 5*time.Second
			}
		}
		if wait > 90*time.Second {
			wait = 90 * time.Second
		}
		fmt.Printf("seed: %s %s — rate limited, waiting %s\n", method, path, wait)
		time.Sleep(wait)
	}
}

func send(client *http.Client, api, token, method, path string, body []byte) (int, []byte, error) {
	var rd io.Reader
	if body != nil {
		rd = bytes.NewReader(body)
	}
	req, err := http.NewRequest(method, api+path, rd)
	if err != nil {
		return 0, nil, err
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	respBody, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	return resp.StatusCode, respBody, err
}
