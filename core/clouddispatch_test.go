package core

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
)

// recordRequests returns a server that answers with status and body, and the
// requests it got.
func recordRequests(t *testing.T, status int, body string) (*httptest.Server, *[]*http.Request, *[]string) {
	t.Helper()
	var requests []*http.Request
	var bodies []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, _ := io.ReadAll(r.Body)
		requests, bodies = append(requests, r), append(bodies, string(data))
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(server.Close)
	return server, &requests, &bodies
}

var testDispatch = cloudDispatch{Pair: "my app", Job: strings.Repeat("ab", 16)}

func TestDispatchToLambda(t *testing.T) {
	server, requests, bodies := recordRequests(t, http.StatusAccepted, "")
	target := &lambdaTarget{
		endpoint: server.URL, region: "eu-west-1", function: "arn:aws:lambda:eu-west-1:123456789012:function:video-encoder",
		credentials: aws.Credentials{AccessKeyID: "AKID", SecretAccessKey: "secret"},
	}
	if status, err := startCloudJob(context.Background(), newDispatchClient(), target, testDispatch); err != nil || status != http.StatusAccepted {
		t.Fatal(status, err)
	}
	r := (*requests)[0]
	if r.URL.Path != "/2015-03-31/functions/arn:aws:lambda:eu-west-1:123456789012:function:video-encoder/invocations" || r.Header.Get("X-Amz-Invocation-Type") != "Event" {
		t.Fatalf("%s %v", r.URL, r.Header)
	}
	if auth := r.Header.Get("Authorization"); !strings.HasPrefix(auth, "AWS4-HMAC-SHA256 Credential=AKID/") || !strings.Contains(auth, "/eu-west-1/lambda/aws4_request") {
		t.Fatalf("signature %q", auth)
	}
	// The event is what the function's handler reads.
	if got, err := parseCloudDispatch(strings.NewReader((*bodies)[0])); err != nil || got != testDispatch {
		t.Fatalf("%+v %v", got, err)
	}
}

func TestDispatchToAzureBatch(t *testing.T) {
	login, logins, forms := recordRequests(t, http.StatusOK, `{"access_token":"entra-token","expires_in":3599}`)
	server, requests, bodies := recordRequests(t, http.StatusCreated, "")
	target := &batchTarget{jobURL: server.URL + "/jobs/encode", image: "ghcr.io/example/encoder:1", tokenURL: login.URL, clientID: "id", clientSecret: "s&cret"}
	client := newDispatchClient()
	for range 2 {
		if status, err := startCloudJob(context.Background(), client, target, testDispatch); err != nil || status != http.StatusCreated {
			t.Fatal(status, err)
		}
	}
	if len(*logins) != 1 || !strings.Contains((*forms)[0], "client_secret=s%26cret") {
		t.Fatalf("signed in %d times with %v", len(*logins), *forms)
	}
	r := (*requests)[0]
	if r.URL.Path != "/jobs/encode/tasks" || r.URL.Query().Get("api-version") == "" || r.Header.Get("Authorization") != "Bearer entra-token" {
		t.Fatalf("%s %v", r.URL, r.Header)
	}
	type task struct {
		ID                  string
		CommandLine         string
		ContainerSettings   struct{ ImageName, ContainerRunOptions string }
		EnvironmentSettings []struct{ Name, Value string }
	}
	var first, second task
	for i, v := range []*task{&first, &second} {
		if err := json.Unmarshal([]byte((*bodies)[i]), v); err != nil {
			t.Fatal(err)
		}
	}
	if first.ID == second.ID || len(first.ID) > 64 {
		t.Fatalf("task ids %q %q", first.ID, second.ID)
	}
	if first.ContainerSettings.ImageName != target.image || !strings.HasSuffix(first.CommandLine, "/cloudencoder") {
		t.Fatalf("%+v", first)
	}
	env := map[string]string{}
	for _, e := range first.EnvironmentSettings {
		env[e.Name] = e.Value
	}
	if env["ENCODE_PAIR"] != testDispatch.Pair || env["ENCODE_JOB"] != testDispatch.Job {
		t.Fatalf("environment %v", env)
	}
}

func TestDispatchErrorsSayWhyWithoutTheURL(t *testing.T) {
	server, _, _ := recordRequests(t, http.StatusForbidden, `{"code":"AuthorizationPermissionMismatch"}`)
	target := &httpTarget{url: server.URL + "/secret-path", token: "t"}
	status, err := startCloudJob(context.Background(), newDispatchClient(), target, testDispatch)
	if status != http.StatusForbidden || !strings.Contains(err.Error(), "AuthorizationPermissionMismatch") {
		t.Fatal(status, err)
	}
	server.Close()
	if status, err := startCloudJob(context.Background(), newDispatchClient(), target, testDispatch); status != 0 || err == nil || strings.Contains(err.Error(), "secret-path") {
		t.Fatal(status, err)
	}
	// A redirect must not carry the token elsewhere.
	other, seen, _ := recordRequests(t, http.StatusOK, "")
	moved := httptest.NewServer(http.RedirectHandler(other.URL, http.StatusTemporaryRedirect))
	defer moved.Close()
	if _, err := startCloudJob(context.Background(), newDispatchClient(), &httpTarget{url: moved.URL, token: "t"}, testDispatch); err == nil || len(*seen) != 0 {
		t.Fatalf("followed a redirect: %v", err)
	}
}
