package operator

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	configv1 "github.com/openshift/api/config/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	toolscache "k8s.io/client-go/tools/cache"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
)

func TestTLSObserverReadiness(test *testing.T) {
	informer := &tlsEventInformer{}
	shared := &tlsInformerCache{informer: informer}
	profile := &tlsProfile{watch: true}
	ready, err := setupTLSProfileWatch(context.Background(), shared, func() { test.Error("unchanged policy cancelled the manager") }, profile)
	if err != nil || ready == nil {
		test.Fatalf("readiness setup failed: %v", err)
	}
	request := httptest.NewRequest(http.MethodGet, "/readyz", nil)
	handler := &healthz.Handler{Checks: map[string]healthz.Checker{"webhook": healthz.Ping, "tls-profile": ready}}
	readyz := http.StripPrefix("/readyz", handler)
	response := httptest.NewRecorder()
	readyz.ServeHTTP(response, request)
	if response.Code != http.StatusInternalServerError {
		test.Fatal("readyz passed before the TLS handler registration synced")
	}
	if err := healthz.Ping(request); err != nil {
		test.Fatal("TLS readiness changed liveness")
	}
	informer.registration.synced.Store(true)
	response = httptest.NewRecorder()
	readyz.ServeHTTP(response, request)
	if response.Code != http.StatusOK {
		test.Fatal("readyz failed after the TLS handler registration synced")
	}
	unchanged := &configv1.APIServer{ObjectMeta: metav1.ObjectMeta{Name: "cluster"}}
	informer.handler.OnAdd(unchanged, true)
	informer.handler.OnUpdate(unchanged, unchanged)
	if err := ready(request); err != nil {
		test.Fatal("normal events changed the initial-sync readiness check")
	}
}

func TestShouldRestart(test *testing.T) {
	test.Parallel()
	strict := configv1.TLSAdherencePolicyStrictAllComponents
	legacy := configv1.TLSAdherencePolicyLegacyAdheringComponentsOnly
	profile := customTLSProfile(configv1.TLSGroupSecP256r1)
	versionProfile := profile.DeepCopy()
	versionProfile.Custom.MinTLSVersion = configv1.VersionTLS13
	cipherProfile := profile.DeepCopy()
	cipherProfile.Custom.Ciphers = []string{"ECDHE-RSA-AES256-GCM-SHA384"}
	invalidProfile := profile.DeepCopy()
	invalidProfile.Custom.MinTLSVersion = "invalid"
	for _, testCase := range []struct {
		name             string
		initial          *tlsProfile
		currentAdherence configv1.TLSAdherencePolicy
		currentProfile   *configv1.TLSSecurityProfile
		cancel           bool
	}{
		{name: "identical", initial: &tlsProfile{spec: profile, adherence: strict}, currentAdherence: strict, currentProfile: profile},
		{name: "group only", initial: &tlsProfile{spec: profile, adherence: strict}, currentAdherence: strict, currentProfile: customTLSProfile(configv1.TLSGroupSecP384r1), cancel: true},
		{name: "minimum version", initial: &tlsProfile{spec: profile, adherence: strict}, currentAdherence: strict, currentProfile: versionProfile, cancel: true},
		{name: "cipher only", initial: &tlsProfile{spec: profile, adherence: strict}, currentAdherence: strict, currentProfile: cipherProfile, cancel: true},
		{name: "invalid desired policy still cancels", initial: &tlsProfile{spec: profile, adherence: strict}, currentAdherence: strict, currentProfile: invalidProfile, cancel: true},
		{name: "raw group order", initial: &tlsProfile{spec: customTLSProfile(configv1.TLSGroupSecP256r1, configv1.TLSGroupSecP384r1), adherence: strict}, currentAdherence: strict, currentProfile: customTLSProfile(configv1.TLSGroupSecP384r1, configv1.TLSGroupSecP256r1), cancel: true},
		{name: "legacy ignores profile", initial: &tlsProfile{adherence: legacy}, currentAdherence: legacy, currentProfile: profile},
		{name: "unset to legacy", initial: &tlsProfile{}, currentAdherence: legacy, currentProfile: profile},
		{name: "legacy to strict", initial: &tlsProfile{adherence: legacy}, currentAdherence: strict, currentProfile: profile, cancel: true},
		{name: "strict to legacy", initial: &tlsProfile{spec: profile, adherence: strict}, currentAdherence: legacy, currentProfile: profile, cancel: true},
		{name: "unknown honors", initial: &tlsProfile{spec: profile, adherence: strict}, currentAdherence: "future", currentProfile: profile},
		{name: "fallback sentinel to legacy", initial: &tlsProfile{adherence: strict}, currentAdherence: legacy, cancel: true},
		{name: "fallback sentinel to desired", initial: &tlsProfile{adherence: strict}, currentAdherence: strict, currentProfile: profile, cancel: true},
		{name: "fallback sentinel to nil", initial: &tlsProfile{adherence: strict}, currentAdherence: strict},
		{name: "nil to explicit intermediate", initial: &tlsProfile{adherence: strict}, currentAdherence: strict, currentProfile: &configv1.TLSSecurityProfile{Type: configv1.TLSProfileIntermediateType}, cancel: true},
	} {
		test.Run(testCase.name, func(test *testing.T) {
			test.Parallel()
			apiServer := &configv1.APIServer{ObjectMeta: metav1.ObjectMeta{Name: "cluster", ResourceVersion: "2"}}
			apiServer.Spec.TLSAdherence = testCase.currentAdherence
			apiServer.Spec.TLSSecurityProfile = testCase.currentProfile
			for range 2 {
				if got := shouldRestart(apiServer, testCase.initial); got != testCase.cancel {
					test.Fatalf("restart=%v, want=%v", got, testCase.cancel)
				}
			}
		})
	}
}

func TestTLSObserverRegistrationErrors(test *testing.T) {
	failure := errors.New("registration fixture")
	for _, testCase := range []struct {
		name     string
		getError error
		addError error
		message  string
	}{
		{name: "get informer", getError: failure, message: "get APIServer informer:"},
		{name: "add handler", addError: failure, message: "register APIServer handler:"},
	} {
		test.Run(testCase.name, func(test *testing.T) {
			informer := &tlsEventInformer{err: testCase.addError}
			shared := &tlsInformerCache{informer: informer, err: testCase.getError}
			ready, err := setupTLSProfileWatch(context.Background(), shared, func() { test.Error("registration failure cancelled manager") }, &tlsProfile{watch: true})
			if !errors.Is(err, failure) || !strings.HasPrefix(err.Error(), testCase.message) || !shared.requested || informer.handler != nil {
				test.Fatalf("registration error=%v requested=%v handler=%v", err, shared.requested, informer.handler)
			}
			if ready != nil {
				test.Fatal("registration failure returned a readiness check")
			}
		})
	}
	shared := &tlsInformerCache{}
	if ready, err := setupTLSProfileWatch(context.Background(), shared, nil, &tlsProfile{}); err != nil || shared.requested || ready != nil {
		test.Fatalf("disabled observer registered informer: %v", err)
	}
}

func TestTLSObserverEventsUseStartupBaseline(test *testing.T) {
	baseline := &tlsProfile{spec: customTLSProfile(configv1.TLSGroupSecP256r1), adherence: configv1.TLSAdherencePolicyStrictAllComponents, watch: true}
	unchanged := &configv1.APIServer{ObjectMeta: metav1.ObjectMeta{Name: "cluster"}}
	unchanged.Spec.TLSAdherence = baseline.adherence
	unchanged.Spec.TLSSecurityProfile = baseline.spec.DeepCopy()
	changed := unchanged.DeepCopy()
	changed.Spec.TLSSecurityProfile = customTLSProfile(configv1.TLSGroupSecP384r1)
	other := changed.DeepCopy()
	other.Name = "other"
	for _, testCase := range []struct {
		name  string
		event func(toolscache.ResourceEventHandler)
		want  int
	}{
		{name: "initial Add closes read watch gap", event: func(handler toolscache.ResourceEventHandler) { handler.OnAdd(changed, true) }, want: 1},
		{name: "coalesced update", event: func(handler toolscache.ResourceEventHandler) { handler.OnUpdate(changed, changed) }, want: 1},
		{name: "repeated resync", event: func(handler toolscache.ResourceEventHandler) {
			handler.OnUpdate(changed, changed)
			handler.OnUpdate(changed, changed)
		}, want: 2},
		{name: "baseline resync", event: func(handler toolscache.ResourceEventHandler) { handler.OnUpdate(unchanged, unchanged) }},
		{name: "return to baseline", event: func(handler toolscache.ResourceEventHandler) { handler.OnUpdate(changed, unchanged) }},
		{name: "wrong Add type", event: func(handler toolscache.ResourceEventHandler) { handler.OnAdd(&metav1.Status{}, true) }},
		{name: "wrong Update type", event: func(handler toolscache.ResourceEventHandler) { handler.OnUpdate(changed, &metav1.Status{}) }},
		{name: "typed nil", event: func(handler toolscache.ResourceEventHandler) { handler.OnAdd((*configv1.APIServer)(nil), true) }},
		{name: "other Add", event: func(handler toolscache.ResourceEventHandler) { handler.OnAdd(other, true) }},
		{name: "other Update", event: func(handler toolscache.ResourceEventHandler) { handler.OnUpdate(unchanged, other) }},
		{name: "delete waits for later Add", event: func(handler toolscache.ResourceEventHandler) { handler.OnDelete(changed) }},
	} {
		test.Run(testCase.name, func(test *testing.T) {
			informer := &tlsEventInformer{}
			shared := &tlsInformerCache{informer: informer}
			cancellations := 0
			if _, err := setupTLSProfileWatch(context.Background(), shared, func() { cancellations++ }, baseline); err != nil {
				test.Fatal(err)
			}
			testCase.event(informer.handler)
			if cancellations != testCase.want {
				test.Fatalf("cancellations=%d want=%d", cancellations, testCase.want)
			}
			if baseline.spec.Custom.Groups[0] != configv1.TLSGroupSecP256r1 {
				test.Fatal("observer mutated startup baseline")
			}
		})
	}
}

type tlsObserverPanicValue struct {
	formatted *bool
}

func (value tlsObserverPanicValue) String() string {
	*value.formatted = true
	return "SYNTHETIC_PANIC_PAYLOAD"
}

const (
	tlsObserverRestartMessage = "cluster TLS configuration changed, shutting down to re-apply it"
	tlsObserverPanicMessage   = "recovered panic in TLS profile observer; event processing may be incomplete"
)

func TestTLSObserverRecoversPanics(test *testing.T) {
	for _, event := range []string{"Add", "Update"} {
		for _, payload := range []string{"nil", "string", "error", "map", "object", "stringer"} {
			test.Run(event+"/"+payload, func(test *testing.T) {
				defer func() {
					if recover() != nil {
						test.Error("TLS observer callback let a controlled panic escape")
					}
				}()
				formatted := false
				var panicValue any
				switch payload {
				case "string":
					panicValue = "SYNTHETIC_PANIC_PAYLOAD"
				case "error":
					panicValue = errors.New("SYNTHETIC_PANIC_PAYLOAD")
				case "map":
					panicValue = map[string]string{"token": "SYNTHETIC_PANIC_PAYLOAD"}
				case "object":
					panicValue = &configv1.APIServer{ObjectMeta: metav1.ObjectMeta{Name: "SYNTHETIC_PANIC_PAYLOAD"}}
				case "stringer":
					panicValue = tlsObserverPanicValue{formatted: &formatted}
				}
				var diagnostics bytes.Buffer
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				ctx = ctrl.LoggerInto(ctx, zap.New(zap.WriteTo(&diagnostics)))
				baseline := &tlsProfile{spec: customTLSProfile(configv1.TLSGroupSecP256r1), adherence: configv1.TLSAdherencePolicyStrictAllComponents, watch: true}
				unchanged := &configv1.APIServer{ObjectMeta: metav1.ObjectMeta{Name: "cluster"}}
				unchanged.Spec.TLSAdherence = baseline.adherence
				unchanged.Spec.TLSSecurityProfile = baseline.spec.DeepCopy()
				changed := unchanged.DeepCopy()
				changed.Spec.TLSSecurityProfile = customTLSProfile(configv1.TLSGroupSecP384r1)
				informer := &tlsEventInformer{}
				shared := &tlsInformerCache{informer: informer}
				calls := 0
				if _, err := setupTLSProfileWatch(ctx, shared, func() {
					calls++
					if calls == 1 {
						panic(panicValue)
					}
					cancel()
				}, baseline); err != nil {
					test.Fatal(err)
				}
				if event == "Add" {
					informer.handler.OnAdd(changed, true)
				} else {
					informer.handler.OnUpdate(changed, changed)
				}
				if calls != 1 || ctx.Err() != nil {
					test.Fatal("controlled callback failure changed cancellation policy")
				}
				records := decodeTLSLogRecords(test, diagnostics.Bytes())
				if !reflect.DeepEqual(tlsLogMessages(records), []string{tlsObserverRestartMessage, tlsObserverPanicMessage}) {
					test.Fatal("expected the restart decision followed by one structured panic diagnostic")
				}
				record := records[1]
				if record["level"] != "error" {
					test.Error("panic diagnostic lost its bounded message or severity")
				}
				for _, key := range []string{"panic", "panicGoValue", "object", "error"} {
					if _, exists := record[key]; exists {
						test.Error("panic diagnostic contains an unexpected payload field")
					}
				}
				if formatted || strings.Contains(diagnostics.String(), "SYNTHETIC_PANIC_PAYLOAD") {
					test.Error("panic payload was formatted or logged")
				}
				informer.handler.OnAdd(unchanged, false)
				if calls != 1 || ctx.Err() != nil {
					test.Fatal("unchanged startup baseline caused cancellation after recovery")
				}
				if event == "Add" {
					informer.handler.OnUpdate(changed, changed)
				} else {
					informer.handler.OnAdd(changed, false)
				}
				if calls != 2 || ctx.Err() != context.Canceled {
					test.Fatal("later policy event was not handled by the registered observer")
				}
				if !reflect.DeepEqual(tlsLogMessages(decodeTLSLogRecords(test, diagnostics.Bytes())), []string{tlsObserverRestartMessage, tlsObserverPanicMessage, tlsObserverRestartMessage}) {
					test.Error("later events emitted diagnostics other than one restart decision")
				}
				if baseline.spec.Custom.Groups[0] != configv1.TLSGroupSecP256r1 {
					test.Error("panic recovery changed the raw startup baseline")
				}
			})
		}
	}
}
