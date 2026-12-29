package operator

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	configv1 "github.com/openshift/api/config/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	operatorconfig "github.com/openshift/external-dns-operator/pkg/operator/config"
)

func TestResolveTLSProfile(test *testing.T) {
	test.Parallel()
	resource := schema.GroupResource{Group: configv1.GroupName, Resource: "apiservers"}
	for _, testCase := range []struct {
		name       string
		readError  error
		adherence  configv1.TLSAdherencePolicy
		selected   bool
		nilProfile bool
	}{
		{name: "GET missing", readError: apierrors.NewNotFound(resource, "cluster")},
		{name: "GET forbidden", readError: apierrors.NewForbidden(resource, "cluster", errors.New("denied"))},
		{name: "GET timeout", readError: context.DeadlineExceeded},
		{name: "unset"},
		{name: "legacy", adherence: configv1.TLSAdherencePolicyLegacyAdheringComponentsOnly},
		{name: "strict", adherence: configv1.TLSAdherencePolicyStrictAllComponents, selected: true},
		{name: "strict nil profile", adherence: configv1.TLSAdherencePolicyStrictAllComponents, nilProfile: true},
		{name: "unknown honors", adherence: "future", selected: true},
	} {
		test.Run(testCase.name, func(test *testing.T) {
			test.Parallel()
			apiServer := &configv1.APIServer{ObjectMeta: metav1.ObjectMeta{Name: "cluster"}}
			apiServer.Spec.TLSAdherence = testCase.adherence
			if !testCase.nilProfile {
				apiServer.Spec.TLSSecurityProfile = customTLSProfile(configv1.TLSGroupSecP256r1)
			}
			var reader client.Reader = fake.NewClientBuilder().WithScheme(GetOperatorScheme()).WithObjects(apiServer).Build()
			if testCase.readError != nil {
				reader = errorReader{err: testCase.readError}
			}
			profile := resolveTLSProfile(context.Background(), reader)
			if !profile.watch || (profile.spec != nil) != testCase.selected {
				test.Fatalf("profile=%+v", profile)
			}
			if testCase.readError != nil && profile.adherence != configv1.TLSAdherencePolicyStrictAllComponents {
				test.Fatal("failed read did not retain Strict fallback sentinel")
			}
			policy, err := tlsConfigFromProfile(context.Background(), profile.spec)
			if err != nil {
				test.Fatal(err)
			}
			wantVersion := uint16(tls.VersionTLS12)
			if policy.MinVersion != wantVersion {
				test.Fatalf("selected minimum=%d want=%d", policy.MinVersion, wantVersion)
			}
		})
	}
}

func TestNonOpenShiftSkipsTLSProfile(test *testing.T) {
	test.Parallel()
	for _, detectionEnabled := range []bool{false, true} {
		test.Run(fmt.Sprintf("platform-detection=%v", detectionEnabled), func(test *testing.T) {
			test.Parallel()
			var detectionRequests atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
				detectionRequests.Add(1)
				if request.URL.Path != "/apis/operator.openshift.io/v1" {
					test.Errorf("unexpected platform request: %s", request.URL.Path)
				}
				response.Header().Set("Content-Type", "application/json")
				if err := json.NewEncoder(response).Encode(&metav1.APIResourceList{GroupVersion: "operator.openshift.io/v1"}); err != nil {
					test.Errorf("write fixture: %v", err)
				}
			}))
			defer server.Close()
			config := &operatorconfig.Config{EnablePlatformDetection: detectionEnabled}
			if err := config.DetectPlatform(&rest.Config{Host: server.URL}); err != nil {
				test.Fatal(err)
			}
			wantRequests := int32(0)
			if detectionEnabled {
				wantRequests = 1
			}
			if config.IsOpenShift || detectionRequests.Load() != wantRequests {
				test.Fatalf("platform result=%v requests=%d want=%d", config.IsOpenShift, detectionRequests.Load(), wantRequests)
			}
			profile, err := loadTLSProfile(context.Background(), nil, config.IsOpenShift)
			if err != nil || profile == nil || profile.watch || profile.spec != nil {
				test.Fatalf("non-OpenShift loaded centralized profile: %+v %v", profile, err)
			}
			if ready, err := setupTLSProfileWatch(context.Background(), nil, nil, profile); err != nil || ready != nil {
				test.Fatal(err)
			}
			policy, err := tlsConfigFromProfile(context.Background(), profile.spec)
			if err != nil || policy.MinVersion != tls.VersionTLS12 {
				test.Fatalf("non-OpenShift default differs: %+v %v", policy, err)
			}
		})
	}
}

func TestInitialReadIsBounded(test *testing.T) {
	test.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), time.Millisecond)
	defer cancel()
	reader := &deadlineReader{}
	profile := resolveTLSProfile(ctx, reader)
	if !profile.watch || reader.deadline.IsZero() || time.Until(reader.deadline) > apiServerGetTimeout {
		test.Fatalf("bounded fallback failed: %v", profile)
	}
}

func TestLoadTLSProfileHTTP(test *testing.T) {
	test.Parallel()
	for _, testCase := range []struct {
		name      string
		getStatus int
	}{
		{name: "served", getStatus: http.StatusOK},
		{name: "initial GET forbidden", getStatus: http.StatusForbidden},
		{name: "initial GET not found", getStatus: http.StatusNotFound},
	} {
		test.Run(testCase.name, func(test *testing.T) {
			test.Parallel()
			var singletonReads atomic.Int32
			var discoveryReads atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
				if request.Header.Get("Authorization") != "Bearer fixture-token" {
					test.Error("startup request lost configured authentication")
				}
				response.Header().Set("Content-Type", "application/json")
				status := testCase.getStatus
				var body any = &configv1.APIServer{TypeMeta: metav1.TypeMeta{APIVersion: configv1.GroupVersion.String(), Kind: "APIServer"}, ObjectMeta: metav1.ObjectMeta{Name: "cluster"}}
				switch request.URL.Path {
				case "/apis/config.openshift.io/v1":
					discoveryReads.Add(1)
					status = http.StatusOK
					body = &metav1.APIResourceList{GroupVersion: configv1.GroupVersion.String(), APIResources: []metav1.APIResource{{Name: "apiservers", Kind: "APIServer"}}}
				case "/apis/config.openshift.io/v1/apiservers/cluster":
					singletonReads.Add(1)
				default:
					test.Errorf("unexpected TLS request: %s", request.URL.Path)
				}
				if status != http.StatusOK {
					body = &metav1.Status{Status: metav1.StatusFailure, Code: int32(status)}
				}
				response.WriteHeader(status)
				if err := json.NewEncoder(response).Encode(body); err != nil {
					test.Errorf("write fixture: %v", err)
				}
			}))
			defer server.Close()
			profile, err := loadTLSProfile(context.Background(), &rest.Config{Host: server.URL, BearerToken: "fixture-token"}, true)
			if err != nil {
				test.Fatalf("profile=%+v err=%v", profile, err)
			}
			if !profile.watch {
				test.Fatalf("watch=%v", profile.watch)
			}
			if singletonReads.Load() != 1 || discoveryReads.Load() != 1 {
				test.Fatalf("singleton reads=%d discovery reads=%d", singletonReads.Load(), discoveryReads.Load())
			}
			policy, err := tlsConfigFromProfile(context.Background(), profile.spec)
			if err != nil || policy.MinVersion != tls.VersionTLS12 {
				test.Fatalf("read/default path did not select Intermediate: %+v %v", policy, err)
			}
		})
	}
}
