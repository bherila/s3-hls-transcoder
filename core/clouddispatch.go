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
	lambdaARN      = regexp.MustCompile(`^arn:(aws[a-z-]*):lambda:([a-z0-9-]+):\d{12}:function:[A-Za-z0-9_-]+(:[A-Za-z0-9_$-]+)?$`)
	awsQueueARN    = regexp.MustCompile(`^arn:(aws[a-z-]*):batch:([a-z0-9-]+):\d{12}:job-queue/[A-Za-z0-9_-]{1,128}$`)
	azureBatchHost = regexp.MustCompile(`^[a-z0-9]+\.[a-z0-9]+\.batch\.azure\.com$`)
	azureBatchPath = regexp.MustCompile(`^/jobs/[A-Za-z0-9_-]{1,64}/?$`)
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
		return &lambdaTarget{awsAPI: newAWSAPI("lambda", m[1], m[2], v[0], v[1]), function: raw}, nil
	}
	if m := awsQueueARN.FindStringSubmatch(raw); m != nil {
		v, err := required("CLOUD_ENCODE_ACCESS_KEY_ID", "CLOUD_ENCODE_SECRET_ACCESS_KEY", "CLOUD_ENCODE_JOB_DEFINITION")
		if err != nil {
			return nil, err
		}
		return &awsBatchTarget{awsAPI: newAWSAPI("batch", m[1], m[2], v[0], v[1]), queue: raw, definition: v[2]}, nil
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") {
		return nil, errors.New("CLOUD_ENCODE_TARGET must be an https URL, the ARN of an AWS Lambda function or AWS Batch job queue, or an Azure Batch job URL")
	}
	if u.Scheme == "http" && !isLoopbackHost(u.Hostname()) {
		return nil, errors.New("CLOUD_ENCODE_TARGET must use https unless it is a loopback address: credentials are sent with every request")
	}
	if azureBatchHost.MatchString(u.Host) {
		if !azureBatchPath.MatchString(u.Path) || u.RawQuery != "" {
			return nil, errors.New("an Azure Batch CLOUD_ENCODE_TARGET must look like https://<account>.<region>.batch.azure.com/jobs/<job>")
		}
		v, err := required("CLOUD_ENCODE_IMAGE", "CLOUD_ENCODE_TENANT_ID", "CLOUD_ENCODE_CLIENT_ID", "CLOUD_ENCODE_CLIENT_SECRET")
		if err != nil {
			return nil, err
		}
		return &azureBatchTarget{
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

// setting is an environment variable, as both services named Batch spell it.
type setting struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

// environment starts cmd/cloudencoder on one job.
func (d cloudDispatch) environment() []setting {
	return []setting{{"ENCODE_PAIR", d.Pair}, {"ENCODE_JOB", d.Job}}
}

// awsAPI signs calls to one AWS service.
type awsAPI struct {
	endpoint, service, region string
	credentials               aws.Credentials
}

func newAWSAPI(service, partition, region, keyID, secret string) awsAPI {
	suffix := "amazonaws.com"
	if partition == "aws-cn" {
		suffix += ".cn"
	}
	return awsAPI{
		endpoint: "https://" + service + "." + region + "." + suffix, service: service, region: region,
		credentials: aws.Credentials{AccessKeyID: keyID, SecretAccessKey: secret},
	}
}

func (a awsAPI) post(ctx context.Context, path string, header map[string]string, body any) (*http.Request, error) {
	req, data, err := newJSONRequest(ctx, a.endpoint+path, "application/json", body)
	if err != nil {
		return nil, err
	}
	for name, value := range header {
		req.Header.Set(name, value)
	}
	sum := sha256.Sum256(data)
	return req, v4.NewSigner().SignHTTP(ctx, a.credentials, req, hex.EncodeToString(sum[:]), a.service, a.region, time.Now())
}

// lambdaTarget invokes an AWS Lambda function asynchronously.
type lambdaTarget struct {
	awsAPI
	function string
}

func (t *lambdaTarget) request(ctx context.Context, _ *http.Client, job cloudDispatch) (*http.Request, error) {
	return t.post(ctx, "/2015-03-31/functions/"+url.PathEscape(t.function)+"/invocations", map[string]string{"X-Amz-Invocation-Type": "Event"}, job)
}

// awsBatchTarget submits a job to an AWS Batch queue. The job definition holds
// the image, the machine and the encoder's own environment.
type awsBatchTarget struct {
	awsAPI
	queue, definition string
}

func (t *awsBatchTarget) request(ctx context.Context, _ *http.Client, job cloudDispatch) (*http.Request, error) {
	return t.post(ctx, "/v1/submitjob", nil, map[string]any{
		"jobName": "encode-" + job.Job, "jobQueue": t.queue, "jobDefinition": t.definition,
		"containerOverrides": map[string]any{"environment": job.environment()},
	})
}

const azureBatchAPIVersion = "2026-10-01"

// azureBatchTarget adds a container task to an Azure Batch job, whose pool holds
// Spot machines. Batch starts a task again if its machine is taken away.
type azureBatchTarget struct {
	jobURL, image                    string
	tokenURL, clientID, clientSecret string

	mu           sync.Mutex
	token        string
	tokenExpires time.Time
}

func (t *azureBatchTarget) request(ctx context.Context, client *http.Client, job cloudDispatch) (*http.Request, error) {
	token, err := t.accessToken(ctx, client)
	if err != nil {
		return nil, fmt.Errorf("Microsoft Entra ID sign-in: %w", err)
	}
	task := map[string]any{
		// A task id can't be used twice, and a job may be dispatched again.
		"id":          job.Job + "-" + randomHex(4),
		"commandLine": "-- /usr/local/bin/cloudencoder",
		"containerSettings": map[string]string{
			"imageName": t.image, "containerRunOptions": "--entrypoint /sbin/tini",
		},
		"environmentSettings": job.environment(),
		"constraints":         map[string]any{"maxTaskRetryCount": 0, "retentionTime": "P1D"},
	}
	req, _, err := newJSONRequest(ctx, t.jobURL+"/tasks?api-version="+azureBatchAPIVersion, "application/json; odata=minimalmetadata", task)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	return req, nil
}

func (t *azureBatchTarget) accessToken(ctx context.Context, client *http.Client) (string, error) {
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
