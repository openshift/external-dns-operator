package operator

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	configv1 "github.com/openshift/api/config/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/rest"

	operatorconfig "github.com/openshift/external-dns-operator/pkg/operator/config"
)

func TestTLSDiscoveryBeforeServingOptions(test *testing.T) {
	test.Parallel()
	for _, testCase := range []struct {
		name      string
		status    int
		served    bool
		disabled  bool
		wantError string
		malformed bool
	}{
		{name: "served", status: http.StatusOK, served: true},
		{name: "resource absent", status: http.StatusOK},
		{name: "group version absent", status: http.StatusNotFound},
		{name: "platform disabled", disabled: true},
		{name: "unauthorized", status: http.StatusUnauthorized, wantError: "unauthorized"},
		{name: "forbidden", status: http.StatusForbidden, wantError: "forbidden"},
		{name: "API failure", status: http.StatusInternalServerError, wantError: "other"},
		{name: "unavailable", status: http.StatusServiceUnavailable, wantError: "other"},
		{name: "malformed discovery", status: http.StatusOK, malformed: true, wantError: "other"},
	} {
		test.Run(testCase.name, func(test *testing.T) {
			test.Parallel()
			var discoveryReads, singletonReads atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
				if request.Method != http.MethodGet || request.Header.Get("Authorization") != "Bearer fixture-token" {
					test.Error("TLS startup request lost GET method or configured authentication")
				}
				response.Header().Set("Content-Type", "application/json")
				switch request.URL.Path {
				case "/apis/config.openshift.io/v1":
					discoveryReads.Add(1)
					if testCase.malformed {
						if _, err := response.Write([]byte("SYNTHETIC_DISCOVERY_BODY")); err != nil {
							test.Error("write malformed discovery fixture")
						}
						return
					}
					if testCase.status != http.StatusOK {
						response.WriteHeader(testCase.status)
						if err := json.NewEncoder(response).Encode(&metav1.Status{Status: metav1.StatusFailure, Code: int32(testCase.status), Message: "SYNTHETIC_DISCOVERY_BODY"}); err != nil {
							test.Error("encode discovery failure fixture")
						}
						return
					}
					resources := &metav1.APIResourceList{GroupVersion: configv1.GroupVersion.String(), APIResources: []metav1.APIResource{{Name: "other", Kind: "Other"}}}
					if testCase.served {
						resources.APIResources = append(resources.APIResources, metav1.APIResource{Name: "apiservers", Kind: "APIServer"})
					}
					if err := json.NewEncoder(response).Encode(resources); err != nil {
						test.Error("encode discovery fixture")
					}
				case "/apis/config.openshift.io/v1/apiservers/cluster":
					singletonReads.Add(1)
					apiServer := &configv1.APIServer{TypeMeta: metav1.TypeMeta{APIVersion: configv1.GroupVersion.String(), Kind: "APIServer"}, ObjectMeta: metav1.ObjectMeta{Name: "cluster"}}
					apiServer.Spec.TLSAdherence = configv1.TLSAdherencePolicyStrictAllComponents
					if err := json.NewEncoder(response).Encode(apiServer); err != nil {
						test.Error("encode singleton fixture")
					}
				default:
					test.Error("TLS startup attempted untargeted discovery")
					response.WriteHeader(http.StatusNotFound)
				}
			}))
			defer server.Close()
			config := &rest.Config{Host: server.URL, BearerToken: "fixture-token", Timeout: 2 * apiServerGetTimeout}
			opConfig := &operatorconfig.Config{IsOpenShift: !testCase.disabled}
			if testCase.wantError != "" {
				operator, err := New(context.Background(), config, opConfig, func() { test.Error("discovery failure cancelled an unstarted manager") })
				if operator != nil || err == nil || err.Error() != "resolve TLS profile: discover APIServer resource: "+testCase.wantError {
					test.Fatal("discovery failure did not abort New with the bounded reason")
				}
			} else {
				profile, webhookOpts, metricsOpts, err := loadServingOptions(context.Background(), config, opConfig)
				if err != nil || profile == nil || profile.watch != testCase.served {
					test.Fatalf("discovery watch selection failed: %v", err)
				}
				for _, options := range [][]func(*tls.Config){webhookOpts.TLSOpts, metricsOpts.TLSOpts} {
					applied := &tls.Config{}
					for _, option := range options {
						option(applied)
					}
					if applied.MinVersion != tls.VersionTLS12 {
						test.Fatal("discovery fallback did not reach both serving endpoints")
					}
				}
				if !profile.watch {
					shared := &tlsInformerCache{}
					ready, err := setupTLSProfileWatch(context.Background(), shared, nil, profile)
					if err != nil || ready != nil || shared.requested {
						test.Fatal("disabled TLS observer registered a watch or readiness gate")
					}
				}
			}
			wantDiscovery := int32(1)
			if testCase.disabled {
				wantDiscovery = 0
			}
			wantSingleton := int32(0)
			if testCase.served {
				wantSingleton = 1
			}
			if discoveryReads.Load() != wantDiscovery || singletonReads.Load() != wantSingleton {
				test.Fatalf("discovery reads=%d singleton reads=%d", discoveryReads.Load(), singletonReads.Load())
			}
			if config.Timeout != 2*apiServerGetTimeout {
				test.Fatal("TLS discovery mutated the shared operator REST config")
			}
		})
	}
}

type tlsDiscoveryTransport func(*http.Request) (*http.Response, error)

func (transport tlsDiscoveryTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	return transport(request)
}

func TestTLSDiscoveryPlainTextNotFound(test *testing.T) {
	var discoveryReads, otherReads atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		if request.URL.Path != "/apis/config.openshift.io/v1" {
			otherReads.Add(1)
			response.WriteHeader(http.StatusInternalServerError)
			return
		}
		discoveryReads.Add(1)
		http.Error(response, "404 page not found", http.StatusNotFound)
	}))
	defer server.Close()
	profile, err := loadTLSProfile(context.Background(), &rest.Config{Host: server.URL}, true)
	if err != nil || profile == nil || profile.watch || profile.spec != nil {
		test.Fatal("raw discovery 404 without a Status body was not treated as API absence")
	}
	if discoveryReads.Load() != 1 || otherReads.Load() != 0 {
		test.Fatalf("discovery reads=%d other reads=%d", discoveryReads.Load(), otherReads.Load())
	}
}

func TestTLSDiscoveryDefaultDeadline(test *testing.T) {
	var requested atomic.Bool
	config := &rest.Config{Host: "https://unused.invalid", Transport: tlsDiscoveryTransport(func(request *http.Request) (*http.Response, error) {
		requested.Store(true)
		deadline, bounded := request.Context().Deadline()
		if !bounded || time.Until(deadline) > 10*time.Second {
			test.Error("background-context discovery did not impose the ten-second bound")
		}
		return nil, errors.New("SYNTHETIC_TRANSPORT_FAILURE")
	})}
	profile, err := loadTLSProfile(context.Background(), config, true)
	if !requested.Load() || profile != nil || err == nil || err.Error() != "discover APIServer resource: transport" {
		test.Fatal("bounded discovery transport failure was not fatal and sanitized")
	}
}

func TestTLSDiscoveryDeadline(test *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	var requested atomic.Bool
	config := &rest.Config{Host: "https://unused.invalid", Transport: tlsDiscoveryTransport(func(request *http.Request) (*http.Response, error) {
		requested.Store(true)
		deadline, bounded := request.Context().Deadline()
		if !bounded || time.Until(deadline) > apiServerGetTimeout {
			test.Error("TLS discovery request has no bounded deadline")
		}
		<-request.Context().Done()
		return nil, request.Context().Err()
	})}
	profile, err := loadTLSProfile(ctx, config, true)
	if !requested.Load() || profile != nil || err == nil || err.Error() != "discover APIServer resource: timeout" {
		test.Fatal("discovery timeout was not fatal with a bounded diagnostic")
	}
	for _, sensitive := range []string{"https://", "unused.invalid", "SYNTHETIC"} {
		if strings.Contains(err.Error(), sensitive) {
			test.Fatal("discovery diagnostic leaked transport details")
		}
	}
}
