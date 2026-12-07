package resources

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"

	awsclient "github.com/x-qdo/ecsmate/internal/aws"
	"github.com/x-qdo/ecsmate/internal/config"
)

const serviceTagTestARN = "arn:aws:ecs:us-east-1:123456789012:service/stage/web"

type ecsTagExchange struct {
	operation string
	response  string
	status    int
}

func TestApplyServiceTagRequests(t *testing.T) {
	describe := func(propagation, tenant string) ecsTagExchange {
		// Owner is managed outside ecsmate. Environment already matches the manifest.
		service := fmt.Sprintf(`{
			"serviceArn":%q, "serviceName":"web", "status":"ACTIVE", "taskDefinition":"web:1",
			"desiredCount":1, "propagateTags":%q,
			"tags":[{"key":"Owner","value":"external"},{"key":"Environment","value":"stage"},{"key":"Tenant","value":%q}]
		}`, serviceTagTestARN, propagation, tenant)
		return ecsTagExchange{"DescribeServices", `{"services":[` + service + `]}`, http.StatusOK}
	}
	tagOK := ecsTagExchange{"TagResource", "{}", http.StatusOK}
	tagDenied := ecsTagExchange{"TagResource", `{"__type":"AccessDeniedException","message":"tagging denied"}`, http.StatusBadRequest}
	updateOK := ecsTagExchange{"UpdateService", fmt.Sprintf(`{"service":{"serviceArn":%q,"taskDefinition":"web:1"}}`, serviceTagTestARN), http.StatusOK}
	updateDenied := ecsTagExchange{"UpdateService", `{"__type":"AccessDeniedException","message":"update denied"}`, http.StatusBadRequest}

	for _, tc := range []struct {
		name       string
		firstError string
		requests   []ecsTagExchange
	}{
		{
			name:       "tag denial prevents rollout and retry tags before replacing tasks",
			firstError: "tagging denied",
			requests: []ecsTagExchange{
				describe("NONE", "previous"), tagDenied,
				describe("NONE", "previous"), tagOK, updateOK,
				describe("SERVICE", "acme"),
			},
		},
		{
			name:       "retry after update failure skips an already applied tag",
			firstError: "update denied",
			requests: []ecsTagExchange{
				describe("NONE", "previous"), tagOK, updateDenied,
				describe("NONE", "acme"), updateOK,
				describe("SERVICE", "acme"),
			},
		},
		{
			name: "metadata only changes the service tag with propagation already enabled",
			requests: []ecsTagExchange{
				describe("SERVICE", "previous"), tagOK,
				describe("SERVICE", "acme"),
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			manager := newServiceTagTestManager(t, tc.requests)
			ctx := t.Context()
			desired := &config.Service{
				Name: "web", Cluster: "stage", TaskDefinition: "web:1", DesiredCount: 1,
				PropagateTags: "SERVICE", Tags: map[string]string{"Tenant": "acme", "Environment": "stage"},
			}
			apply := func() error {
				t.Helper()
				resource, err := manager.BuildResource(ctx, "web", desired, "web:1")
				if err != nil {
					t.Fatal(err)
				}
				return manager.Apply(ctx, resource)
			}
			if tc.firstError != "" {
				if err := apply(); err == nil || !strings.Contains(err.Error(), tc.firstError) {
					t.Fatalf("first apply error = %v, want %s", err, tc.firstError)
				}
			}
			if err := apply(); err != nil {
				t.Fatal(err)
			}
			if err := apply(); err != nil { // No-op after rediscovery.
				t.Fatal(err)
			}
		})
	}
}

func newServiceTagTestManager(t *testing.T, requests []ecsTagExchange) *ServiceManager {
	t.Helper()
	remaining := make(chan ecsTagExchange, len(requests))
	for _, request := range requests {
		remaining <- request
	}
	close(remaining)
	t.Cleanup(func() {
		if next, missing := <-remaining; missing {
			t.Errorf("missing expected ECS request %s", next.operation)
		}
	})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, operation, _ := strings.Cut(r.Header.Get("X-Amz-Target"), ".")
		want, ok := <-remaining
		if !ok || operation != want.operation {
			t.Errorf("unexpected ECS request %q, wanted %q", operation, want.operation)
			http.Error(w, "unexpected request", http.StatusBadRequest)
			return
		}
		type tag struct{ Key, Value string }
		var input struct {
			Include            []string
			ResourceArn        string
			Tags               []tag
			ForceNewDeployment bool
			PropagateTags      string
		}
		if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
			t.Errorf("reading %s: %v", operation, err)
		}
		switch operation {
		case "DescribeServices":
			if !slices.Equal(input.Include, []string{"TAGS"}) {
				t.Errorf("DescribeServices include = %v, want [TAGS]", input.Include)
			}
		case "TagResource":
			if input.ResourceArn != serviceTagTestARN || !slices.Equal(input.Tags, []tag{{"Tenant", "acme"}}) {
				t.Errorf("TagResource for %q with tags %+v, want only Tenant=acme on %s", input.ResourceArn, input.Tags, serviceTagTestARN)
			}
		case "UpdateService":
			if !input.ForceNewDeployment || input.PropagateTags != "SERVICE" {
				t.Errorf("UpdateService needs SERVICE propagation and a new deployment, got %+v", input)
			}
		}
		w.Header().Set("Content-Type", "application/x-amz-json-1.1")
		w.WriteHeader(want.status)
		_, _ = io.WriteString(w, want.response)
	}))
	t.Cleanup(server.Close)
	t.Setenv("AWS_ENDPOINT_URL_ECS", server.URL)
	t.Setenv("AWS_IGNORE_CONFIGURED_ENDPOINT_URLS", "false")
	t.Setenv("AWS_ACCESS_KEY_ID", "test")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "test")
	t.Setenv("AWS_SESSION_TOKEN", "")
	t.Setenv("AWS_PROFILE", "")
	t.Setenv("AWS_CONFIG_FILE", os.DevNull)
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", os.DevNull)

	client, err := awsclient.NewECSClient(t.Context(), "us-east-1", "stage")
	if err != nil {
		t.Fatal(err)
	}
	return NewServiceManager(client)
}
