package operator

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	configv1 "github.com/openshift/api/config/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/metrics/filters"

	operatorconfig "github.com/openshift/external-dns-operator/pkg/operator/config"
)

func TestServingOptionsPreserveEndpointConfiguration(test *testing.T) {
	policy, err := tlsConfigFromProfile(context.Background(), customTLSProfile(configv1.TLSGroupSecP256r1))
	if err != nil {
		test.Fatal(err)
	}
	for _, disableHTTP2 := range []bool{false, true} {
		config := &operatorconfig.Config{CertDir: "webhook-certs", MetricsTLSCertDir: "metrics-certs", MetricsBindAddress: "0", WebhookDisableHTTP2: disableHTTP2}
		webhookOpts, metricsOpts := servingOptions(config, policy)
		if webhookOpts.CertDir != config.CertDir {
			test.Fatalf("webhook certificate directory=%q", webhookOpts.CertDir)
		}
		if metricsOpts.CertDir != config.MetricsTLSCertDir {
			test.Fatalf("metrics certificate directory=%q", metricsOpts.CertDir)
		}
		if metricsOpts.BindAddress != config.MetricsBindAddress {
			test.Fatalf("metrics bind address=%q", metricsOpts.BindAddress)
		}
		if !metricsOpts.SecureServing {
			test.Fatal("metrics secure serving disabled")
		}
		if metricsOpts.FilterProvider == nil || reflect.ValueOf(metricsOpts.FilterProvider).Pointer() != reflect.ValueOf(filters.WithAuthenticationAndAuthorization).Pointer() {
			test.Fatal("metrics authentication/authorization filter changed")
		}
		for endpoint, options := range map[string][]func(*tls.Config){"metrics": metricsOpts.TLSOpts, "webhook": webhookOpts.TLSOpts} {
			test.Run(fmt.Sprintf("%s/http2-disabled=%v", endpoint, disableHTTP2), func(test *testing.T) {
				certificates := []tls.Certificate{{Certificate: [][]byte{{1, 2, 3}}}}
				roots := x509.NewCertPool()
				callbackConfig := &tls.Config{}
				tlsConfig := &tls.Config{NextProtos: []string{"h2", "http/1.1"}, Certificates: certificates, ClientAuth: tls.RequireAnyClientCert, RootCAs: roots, ClientCAs: roots,
					GetCertificate:     func(*tls.ClientHelloInfo) (*tls.Certificate, error) { return &certificates[0], nil },
					GetConfigForClient: func(*tls.ClientHelloInfo) (*tls.Config, error) { return callbackConfig, nil }}
				for _, option := range options {
					option(tlsConfig)
				}
				if tlsConfig.MinVersion != policy.MinVersion {
					test.Fatalf("minimum TLS version=%d", tlsConfig.MinVersion)
				}
				if !reflect.DeepEqual(tlsConfig.CipherSuites, policy.CipherSuites) {
					test.Fatalf("ciphers=%v", tlsConfig.CipherSuites)
				}
				if !reflect.DeepEqual(tlsConfig.CurvePreferences, policy.CurvePreferences) {
					test.Fatalf("groups=%v", tlsConfig.CurvePreferences)
				}
				if !reflect.DeepEqual(tlsConfig.Certificates, certificates) {
					test.Fatal("certificates changed")
				}
				if tlsConfig.ClientAuth != tls.RequireAnyClientCert {
					test.Fatal("client authentication changed")
				}
				if tlsConfig.RootCAs != roots {
					test.Fatal("root CAs changed")
				}
				if tlsConfig.ClientCAs != roots {
					test.Fatal("client CAs changed")
				}
				if tlsConfig.GetCertificate == nil || tlsConfig.GetConfigForClient == nil {
					test.Fatal("certificate callbacks removed")
				}
				if certificate, err := tlsConfig.GetCertificate(nil); err != nil || certificate != &certificates[0] {
					test.Fatalf("certificate callback changed: %v", err)
				}
				if selected, err := tlsConfig.GetConfigForClient(nil); err != nil || selected != callbackConfig {
					test.Fatalf("config callback changed: %v", err)
				}
				wantProtos := []string{"h2", "http/1.1"}
				if endpoint == "metrics" || disableHTTP2 {
					wantProtos = []string{"http/1.1"}
				}
				if !reflect.DeepEqual(tlsConfig.NextProtos, wantProtos) {
					test.Fatalf("protocols=%v want=%v", tlsConfig.NextProtos, wantProtos)
				}
			})
		}
		config.WebhookDisableHTTP2 = !disableHTTP2
		changed := &tls.Config{NextProtos: []string{"h2", "http/1.1"}}
		for _, option := range webhookOpts.TLSOpts {
			option(changed)
		}
		if (len(changed.NextProtos) == 1) != config.WebhookDisableHTTP2 {
			test.Fatal("webhook HTTP2 callback lost live config pointer")
		}
	}
}

func tlsStartupFixture(test *testing.T, apiServer *configv1.APIServer, status int) *rest.Config {
	test.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		response.Header().Set("Content-Type", "application/json")
		var object any = apiServer
		switch request.URL.Path {
		case "/apis/config.openshift.io/v1":
			object = &metav1.APIResourceList{GroupVersion: configv1.GroupVersion.String(), APIResources: []metav1.APIResource{{Name: "apiservers", Kind: "APIServer", Verbs: metav1.Verbs{"get", "list", "watch"}}}}
		case "/apis/config.openshift.io/v1/apiservers/cluster":
			response.WriteHeader(status)
			if status != http.StatusOK {
				object = &metav1.Status{Status: metav1.StatusFailure, Code: int32(status)}
			}
		default:
			test.Errorf("unexpected startup request: %s", request.URL.Path)
		}
		if err := json.NewEncoder(response).Encode(object); err != nil {
			test.Errorf("encode startup fixture: %v", err)
		}
	}))
	test.Cleanup(server.Close)
	return &rest.Config{Host: server.URL}
}

func TestNewRejectsTLSProfileErrors(test *testing.T) {
	invalid := &configv1.APIServer{TypeMeta: metav1.TypeMeta{APIVersion: configv1.GroupVersion.String(), Kind: "APIServer"}, ObjectMeta: metav1.ObjectMeta{Name: "cluster"}}
	invalid.Spec.TLSAdherence = configv1.TLSAdherencePolicyStrictAllComponents
	invalid.Spec.TLSSecurityProfile = customTLSProfile()
	invalid.Spec.TLSSecurityProfile.Custom.MinTLSVersion = "invalid"
	for _, testCase := range []struct {
		name    string
		config  *rest.Config
		message string
	}{
		{name: "fatal discovery client construction", config: &rest.Config{Host: "https://unused.invalid", TLSClientConfig: rest.TLSClientConfig{CAData: []byte("not a certificate")}}, message: "resolve TLS profile: create TLS discovery client:"},
		{name: "invalid honored minimum", config: tlsStartupFixture(test, invalid, http.StatusOK), message: "convert TLS profile: invalid TLS version"},
	} {
		test.Run(testCase.name, func(test *testing.T) {
			operator, err := New(context.Background(), testCase.config, &operatorconfig.Config{IsOpenShift: true}, func() { test.Error("startup failure cancelled an unstarted manager") })
			if operator != nil || err == nil || !strings.HasPrefix(err.Error(), testCase.message) {
				test.Fatalf("operator=%v error=%v want=%q", operator, err, testCase.message)
			}
			if errors.Unwrap(err) == nil {
				test.Fatal("startup lost underlying error")
			}
		})
	}
}

func TestLoadServingOptionsDefaults(test *testing.T) {
	for _, testCase := range []struct {
		name      string
		openShift bool
		adherence configv1.TLSAdherencePolicy
		status    int
		profile   *configv1.TLSSecurityProfile
		retained  bool
	}{
		{name: "non OpenShift"},
		{name: "unset adherence", openShift: true, status: http.StatusOK, profile: customTLSProfile()},
		{name: "legacy", openShift: true, adherence: configv1.TLSAdherencePolicyLegacyAdheringComponentsOnly, status: http.StatusOK, profile: customTLSProfile()},
		{name: "GET fallback", openShift: true, status: http.StatusForbidden},
		{name: "honored nil", openShift: true, adherence: configv1.TLSAdherencePolicyStrictAllComponents, status: http.StatusOK},
		{name: "honored unknown type", openShift: true, adherence: configv1.TLSAdherencePolicyStrictAllComponents, status: http.StatusOK, profile: &configv1.TLSSecurityProfile{Type: "unknown"}, retained: true},
		{name: "honored missing Custom", openShift: true, adherence: configv1.TLSAdherencePolicyStrictAllComponents, status: http.StatusOK, profile: &configv1.TLSSecurityProfile{Type: configv1.TLSProfileCustomType}, retained: true},
	} {
		test.Run(testCase.name, func(test *testing.T) {
			var cliCfg *rest.Config
			if testCase.openShift {
				apiServer := &configv1.APIServer{TypeMeta: metav1.TypeMeta{APIVersion: configv1.GroupVersion.String(), Kind: "APIServer"}, ObjectMeta: metav1.ObjectMeta{Name: "cluster"}}
				apiServer.Spec.TLSAdherence = testCase.adherence
				apiServer.Spec.TLSSecurityProfile = testCase.profile
				cliCfg = tlsStartupFixture(test, apiServer, testCase.status)
			}
			profile, webhookOpts, metricsOpts, err := loadServingOptions(context.Background(), cliCfg, &operatorconfig.Config{IsOpenShift: testCase.openShift})
			if err != nil || profile == nil || profile.watch != testCase.openShift || (profile.spec != nil) != testCase.retained {
				test.Fatalf("startup profile=%+v error=%v", profile, err)
			}
			if testCase.retained && !reflect.DeepEqual(profile.spec, testCase.profile) {
				test.Fatal("fallback conversion changed the raw honored startup baseline")
			}
			for _, options := range [][]func(*tls.Config){webhookOpts.TLSOpts, metricsOpts.TLSOpts} {
				config := &tls.Config{}
				for _, option := range options {
					option(config)
				}
				if config.MinVersion != tls.VersionTLS12 {
					test.Fatalf("fallback minimum=%d, want Intermediate", config.MinVersion)
				}
			}
		})
	}
}

func TestLoadServingOptionsHonorsNamedProfiles(test *testing.T) {
	for _, testCase := range []struct {
		profileType configv1.TLSProfileType
		minimum     uint16
	}{
		{profileType: configv1.TLSProfileOldType, minimum: tls.VersionTLS10},
		{profileType: configv1.TLSProfileIntermediateType, minimum: tls.VersionTLS12},
		{profileType: configv1.TLSProfileModernType, minimum: tls.VersionTLS13},
	} {
		test.Run(string(testCase.profileType), func(test *testing.T) {
			apiServer := &configv1.APIServer{TypeMeta: metav1.TypeMeta{APIVersion: configv1.GroupVersion.String(), Kind: "APIServer"}, ObjectMeta: metav1.ObjectMeta{Name: "cluster"}}
			apiServer.Spec.TLSAdherence = configv1.TLSAdherencePolicyStrictAllComponents
			apiServer.Spec.TLSSecurityProfile = &configv1.TLSSecurityProfile{Type: testCase.profileType}
			profile, webhookOpts, metricsOpts, err := loadServingOptions(context.Background(), tlsStartupFixture(test, apiServer, http.StatusOK), &operatorconfig.Config{IsOpenShift: true})
			if err != nil || profile == nil || !reflect.DeepEqual(profile.spec, apiServer.Spec.TLSSecurityProfile) {
				test.Fatal("explicit named profile baseline was not retained")
			}
			for endpoint, options := range map[string][]func(*tls.Config){"webhook": webhookOpts.TLSOpts, "metrics": metricsOpts.TLSOpts} {
				applied := &tls.Config{}
				for _, option := range options {
					option(applied)
				}
				if applied.MinVersion != testCase.minimum {
					test.Fatalf("%s did not preserve the explicit %s minimum", endpoint, testCase.profileType)
				}
			}
		})
	}
}

func TestLoadServingOptionsHonorsStrictCustomProfile(test *testing.T) {
	apiServer := &configv1.APIServer{TypeMeta: metav1.TypeMeta{APIVersion: configv1.GroupVersion.String(), Kind: "APIServer"}, ObjectMeta: metav1.ObjectMeta{Name: "cluster"}}
	apiServer.Spec.TLSAdherence = configv1.TLSAdherencePolicyStrictAllComponents
	apiServer.Spec.TLSSecurityProfile = customTLSProfile(configv1.TLSGroupSecP256r1)
	config := tlsStartupFixture(test, apiServer, http.StatusOK)
	profile, webhookOpts, metricsOpts, err := loadServingOptions(context.Background(), config, &operatorconfig.Config{IsOpenShift: true})
	if err != nil {
		test.Fatal(err)
	}
	if profile == nil || !profile.watch || profile.adherence != configv1.TLSAdherencePolicyStrictAllComponents {
		test.Fatal("startup did not retain Strict profile/watch state")
	}
	if !reflect.DeepEqual(profile.spec, apiServer.Spec.TLSSecurityProfile) {
		test.Fatal("startup did not retain the honored Custom profile")
	}
	for endpoint, options := range map[string][]func(*tls.Config){"webhook": webhookOpts.TLSOpts, "metrics": metricsOpts.TLSOpts} {
		test.Run(endpoint, func(test *testing.T) {
			applied := &tls.Config{}
			for _, option := range options {
				option(applied)
			}
			if applied.MinVersion != tls.VersionTLS12 {
				test.Fatalf("honored minimum=%d, want TLS1.2", applied.MinVersion)
			}
			if !reflect.DeepEqual(applied.CurvePreferences, []tls.CurveID{tls.CurveP256}) {
				test.Fatalf("honored groups=%v, want P256", applied.CurvePreferences)
			}
			if !reflect.DeepEqual(applied.CipherSuites, []uint16{tls.TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256}) {
				test.Fatalf("honored ciphers=%v", applied.CipherSuites)
			}
		})
	}
}
