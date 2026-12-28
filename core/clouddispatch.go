package core

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	v4 "github.com/aws/aws-sdk-go-v2/aws/signer/v4"
)

// Starting a job at a provider. Every provider gets the same two values, the
// pair and the job id, in one authenticated HTTP call. Only the shape of that
// call differs, so a provider is a cloudTarget and everything else is shared.

// cloudDispatchTimeout bounds the call that starts a job.
const cloudDispatchTimeout = 30 * time.Second

// cloudDispatch names a job. It holds no bucket and no credential: the encoder
// has its own configuration.
type cloudDispatch struct {
	Pair string `json:"pair"`
	Job  string `json:"job"`
}

// cloudTarget builds the call that makes a provider start a job.
type cloudTarget interface {
	request(ctx context.Context, client *http.Client, job cloudDispatch) (*http.Request, error)
}

var (
	lambdaARN = regexp.MustCompile(`^arn:(aws[a-z-]*):lambda:([a-z0-9-]+):\d{12}:function:[A-Za-z0-9_-]+(:[A-Za-z0-9_$-]+)?$`)
	batchHost = regexp.MustCompile(`^[a-z0-9]+\.[a-z0-9]+\.batch\.azure\.com$`)
	batchPath = regexp.MustCompile(`^/jobs/[A-Za-z0-9_-]{1,64}/?$`)
)

// loadCloudTarget reads CLOUD_ENCODE_TARGET, whose form says what the provider
// is, and the credentials that provider needs. It returns nil when unset.
func loadCloudTarget() (cloudTarget, error) {
	raw := os.Getenv("CLOUD_ENCODE_TARGET")
	if raw == "" {
		return nil, nil
	}
	required := func(names ...string) ([]string, error) {
		values := make([]string, len(names))
		for i, name := range names {
			if values[i] = os.Getenv(name); values[i] == "" {
				return nil, fmt.Errorf("%s is required with this CLOUD_ENCODE_TARGET", name)
			}
		}
		return values, nil
	}
	if m := lambdaARN.FindStringSubmatch(raw); m != nil {
		v, err := required("CLOUD_ENCODE_ACCESS_KEY_ID", "CLOUD_ENCODE_SECRET_ACCESS_KEY")
		if err != nil {
			return nil, err
		}
		suffix := "amazonaws.com"
		if m[1] == "aws-cn" {
			suffix += ".cn"
		}
		return &lambdaTarget{
			endpoint: "https://lambda." + m[2] + "." + suffix, region: m[2], function: raw,
			credentials: aws.Credentials{AccessKeyID: v[0], SecretAccessKey: v[1]},
		}, nil
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") {
		return nil, errors.New("CLOUD_ENCODE_TARGET must be an https URL, an AWS Lambda function ARN or an Azure Batch job URL")
	}
	if u.Scheme == "http" && !isLoopbackHost(u.Hostname()) {
		return nil, errors.New("CLOUD_ENCODE_TARGET must use https unless it is a loopback address: credentials are sent with every request")
	}
	if batchHost.MatchString(u.Host) {
		if !batchPath.MatchString(u.Path) || u.RawQuery != "" {
			return nil, errors.New("an Azure Batch CLOUD_ENCODE_TARGET must look like https://<account>.<region>.batch.azure.com/jobs/<job>")
		}
		v, err := required("CLOUD_ENCODE_IMAGE", "CLOUD_ENCODE_TENANT_ID", "CLOUD_ENCODE_CLIENT_ID", "CLOUD_ENCODE_CLIENT_SECRET")
		if err != nil {
			return nil, err
		}
		return &batchTarget{
			jobURL: strings.TrimSuffix(raw, "/"), image: v[0],
			tokenURL: "https://login.microsoftonline.com/" + url.PathEscape(v[1]) + "/oauth2/v2.0/token",
			clientID: v[2], clientSecret: v[3],
		}, nil
	}
	v, err := required("CLOUD_ENCODE_TOKEN")
	if err != nil {
		return nil, err
	}
	return &httpTarget{url: raw, token: v[0]}, nil
}

func isLoopbackHost(host string) bool {
	return host == "localhost" || host == "::1" || strings.HasPrefix(host, "127.")
}

func newDispatchClient() *http.Client {
	return &http.Client{
		Timeout: cloudDispatchTimeout,
		// Never forward credentials to another address.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

// startCloudJob asks the provider to start a job. status is 0 if it gave no answer.
func startCloudJob(ctx context.Context, client *http.Client, target cloudTarget, job cloudDispatch) (status int, err error) {
	req, err := target.request(ctx, client, job)
	if err != nil {
		return 0, err
	}
	return sendDispatch(client, req, nil)
}

// sendDispatch sends one request and decodes a 2xx answer into out, if given.
// Its errors never hold the URL, which may contain a secret path.
func sendDispatch(client *http.Client, req *http.Request, out any) (status int, err error) {
	res, err := client.Do(req)
	if err != nil {
		var uerr *url.Error
		if errors.As(err, &uerr) {
			err = uerr.Err
		}
		return 0, err
	}
	defer res.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(res.Body, 64<<10))
	if res.StatusCode < 200 || res.StatusCode > 299 {
		// Providers say in the body which permission or quota is missing.
		return res.StatusCode, fmt.Errorf("HTTP %d: %.300q", res.StatusCode, strings.TrimSpace(string(body)))
	}
	if out != nil {
		if err := json.Unmarshal(body, out); err != nil {
			return res.StatusCode, err
		}
	}
	return res.StatusCode, nil
}

func newJSONRequest(ctx context.Context, url, contentType string, body any) (*http.Request, []byte, error) {
	data, err := json.Marshal(body)
	if err != nil {
		return nil, nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(data))
	if err != nil {
		return nil, nil, err
	}
	req.Header.Set("Content-Type", contentType)
	return req, data, nil
}

// httpTarget is any endpoint that takes the job as JSON with a bearer token:
// the Cloudflare Worker in deploy/cloudflare, or cmd/cloudencoder itself.
type httpTarget struct{ url, token string }

func (t *httpTarget) request(ctx context.Context, _ *http.Client, job cloudDispatch) (*http.Request, error) {
	req, _, err := newJSONRequest(ctx, t.url, "application/json", job)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+t.token)
	// cmd/cloudencoder answers at once when asked to, instead of after the encode.
	req.Header.Set("Prefer", "respond-async")
	return req, nil
}

// lambdaTarget invokes an AWS Lambda function asynchronously.
type lambdaTarget struct {
	endpoint, region, function string
	credentials                aws.Credentials
}

func (t *lambdaTarget) request(ctx context.Context, _ *http.Client, job cloudDispatch) (*http.Request, error) {
	req, data, err := newJSONRequest(ctx, t.endpoint+"/2015-03-31/functions/"+url.PathEscape(t.function)+"/invocations", "application/json", job)
	if err != nil {
		return nil, err
	}
	req.Header.Set("X-Amz-Invocation-Type", "Event")
	sum := sha256.Sum256(data)
	return req, v4.NewSigner().SignHTTP(ctx, t.credentials, req, hex.EncodeToString(sum[:]), "lambda", t.region, time.Now())
}

const batchAPIVersion = "2026-10-01"

// batchTarget adds a container task to an Azure Batch job, whose pool holds
// Spot machines. Batch starts a task again if its machine is taken away.
type batchTarget struct {
	jobURL, image                    string
	tokenURL, clientID, clientSecret string

	mu           sync.Mutex
	token        string
	tokenExpires time.Time
}

func (t *batchTarget) request(ctx context.Context, client *http.Client, job cloudDispatch) (*http.Request, error) {
	token, err := t.accessToken(ctx, client)
	if err != nil {
		return nil, fmt.Errorf("Microsoft Entra ID sign-in: %w", err)
	}
	type setting struct {
		Name  string `json:"name"`
		Value string `json:"value"`
	}
	task := map[string]any{
		// A task id can't be used twice, and a job may be dispatched again.
		"id":          job.Job + "-" + randomHex(4),
		"commandLine": "-- /usr/local/bin/cloudencoder",
		"containerSettings": map[string]string{
			"imageName": t.image, "containerRunOptions": "--entrypoint /sbin/tini",
		},
		"environmentSettings": []setting{{"ENCODE_PAIR", job.Pair}, {"ENCODE_JOB", job.Job}},
		"constraints":         map[string]any{"maxTaskRetryCount": 0, "retentionTime": "P1D"},
	}
	req, _, err := newJSONRequest(ctx, t.jobURL+"/tasks?api-version="+batchAPIVersion, "application/json; odata=minimalmetadata", task)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	return req, nil
}

func (t *batchTarget) accessToken(ctx context.Context, client *http.Client) (string, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.token != "" && time.Until(t.tokenExpires) > 5*time.Minute {
		return t.token, nil
	}
	form := url.Values{
		"grant_type": {"client_credentials"}, "scope": {"https://batch.core.windows.net/.default"},
		"client_id": {t.clientID}, "client_secret": {t.clientSecret},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, t.tokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	var answer struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int    `json:"expires_in"`
	}
	if _, err := sendDispatch(client, req, &answer); err != nil {
		return "", err
	}
	if answer.AccessToken == "" {
		return "", errors.New("the answer holds no token")
	}
	t.token, t.tokenExpires = answer.AccessToken, time.Now().Add(time.Duration(answer.ExpiresIn)*time.Second)
	return t.token, nil
}
