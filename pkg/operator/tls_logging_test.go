package operator

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"testing"
	"time"

	configv1 "github.com/openshift/api/config/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
)

func TestTLSNonHonorDiagnostics(test *testing.T) {
	for _, testCase := range []struct {
		name       string
		adherence  configv1.TLSAdherencePolicy
		mode       string
		readError  error
		diagnostic string
		level      string
	}{
		{name: "unset", mode: "NoOpinion"},
		{name: "legacy", adherence: configv1.TLSAdherencePolicyLegacyAdheringComponentsOnly, mode: "LegacyAdheringComponentsOnly"},
		{name: "honored", adherence: configv1.TLSAdherencePolicyStrictAllComponents},
		{name: "unknown honored", adherence: "future-fixture", diagnostic: "unknown TLS adherence policy, honoring cluster profile", level: "info"},
		{name: "failed read", readError: errors.New("SYNTHETIC_BODY"), diagnostic: "unable to fetch APIServer config, using default TLS profile", level: "error"},
	} {
		test.Run(testCase.name, func(test *testing.T) {
			var output bytes.Buffer
			ctx := ctrl.LoggerInto(context.Background(), zap.New(zap.WriteTo(&output)))
			apiServer := &configv1.APIServer{ObjectMeta: metav1.ObjectMeta{Name: "cluster"}}
			apiServer.Spec.TLSAdherence = testCase.adherence
			apiServer.Spec.TLSSecurityProfile = customTLSProfile("SYNTHETIC_BODY")
			var reader client.Reader = fake.NewClientBuilder().WithScheme(GetOperatorScheme()).WithObjects(apiServer).Build()
			if testCase.readError != nil {
				reader = errorReader{err: testCase.readError}
			}
			profile := resolveTLSProfile(ctx, reader)
			if testCase.mode == "" {
				if testCase.diagnostic == "" {
					if output.Len() != 0 {
						test.Fatal("nonhonor startup message emitted outside a successful nonhonored read")
					}
					return
				}
				var record map[string]any
				if err := json.Unmarshal(output.Bytes(), &record); err != nil {
					test.Fatal("expected exactly one structured context-scoped diagnostic")
				}
				if record["msg"] != testCase.diagnostic || record["level"] != testCase.level || record["logger"] != "tls" {
					test.Fatal("startup diagnostic changed outside a successful nonhonored read")
				}
				if strings.Contains(output.String(), "SYNTHETIC_BODY") {
					test.Fatal("startup diagnostic leaked the profile or read error")
				}
				return
			}
			var record map[string]any
			if err := json.Unmarshal(output.Bytes(), &record); err != nil {
				test.Fatal("expected exactly one structured startup diagnostic")
			}
			if record["msg"] != "cluster TLS profile is not honored, using default TLS profile" || record["level"] != "info" || record["adherence"] != testCase.mode || record["profile"] != "Intermediate" {
				test.Fatal("startup nonhonor diagnostic is missing its fixed decision fields")
			}
			if strings.Contains(output.String(), "SYNTHETIC_BODY") {
				test.Fatal("nonhonor diagnostic leaked the profile")
			}
			initialBytes := output.Len()
			informer := &tlsEventInformer{}
			if _, err := setupTLSProfileWatch(ctx, &tlsInformerCache{informer: informer}, func() { test.Error("ignored profile cancelled manager") }, profile); err != nil {
				test.Fatal(err)
			}
			informer.handler.OnAdd(apiServer, true)
			informer.handler.OnUpdate(apiServer, apiServer)
			if output.Len() != initialBytes {
				test.Fatal("observer repeated the startup nonhonor diagnostic")
			}
		})
	}
}

func TestTLSDiagnosticsUseContextLogger(test *testing.T) {
	var output bytes.Buffer
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ctx = ctrl.LoggerInto(ctx, zap.New(zap.WriteTo(&output)).WithValues("contextFixture", "kept"))
	readErr := &url.Error{Op: "Get", URL: "https://SYNTHETIC_HOST.invalid/apis?token=SYNTHETIC_QUERY", Err: errors.New("SYNTHETIC_BODY")}
	if profile := resolveTLSProfile(ctx, errorReader{err: readErr}); profile == nil || !profile.watch || profile.spec != nil {
		test.Fatal("failed singleton read did not select the watched default")
	}
	apiServer := &configv1.APIServer{ObjectMeta: metav1.ObjectMeta{Name: "cluster"}}
	apiServer.Spec.TLSAdherence = "future-fixture"
	apiServer.Spec.TLSSecurityProfile = customTLSProfile(configv1.TLSGroupSecP256r1)
	baseline := resolveTLSProfile(ctx, fake.NewClientBuilder().WithScheme(GetOperatorScheme()).WithObjects(apiServer).Build())
	if baseline == nil || baseline.spec == nil || baseline.adherence != "future-fixture" {
		test.Fatal("unknown adherence did not honor the cluster profile")
	}
	if _, err := tlsConfigFromProfile(ctx, customTLSProfile("unsupported-fixture")); err != nil {
		test.Fatal(err)
	}
	informer := &tlsEventInformer{}
	if _, err := setupTLSProfileWatch(ctx, &tlsInformerCache{informer: informer}, cancel, baseline); err != nil {
		test.Fatal(err)
	}
	changed := apiServer.DeepCopy()
	changed.Spec.TLSSecurityProfile = customTLSProfile("SYNTHETIC_BODY")
	informer.handler.OnUpdate(apiServer, changed)
	if ctx.Err() != context.Canceled {
		test.Fatal("honored profile change did not cancel the manager")
	}
	wantFields := map[string]map[string]string{
		"unable to fetch APIServer config, using default TLS profile": {"reason": "transport"},
		"unknown TLS adherence policy, honoring cluster profile":      {"adherence": "future-fixture"},
		"skipping unsupported TLS group":                              {"group": "unsupported-fixture"},
		tlsObserverRestartMessage:                                     {"oldAdherence": "future-fixture", "newAdherence": "future-fixture"},
	}
	seen := map[string]int{}
	for _, record := range decodeTLSLogRecords(test, output.Bytes()) {
		message, _ := record["msg"].(string)
		fields, known := wantFields[message]
		if !known {
			test.Fatalf("unexpected TLS diagnostic %q", message)
		}
		seen[message]++
		if record["contextFixture"] != "kept" || record["logger"] != "tls" {
			test.Errorf("diagnostic %q did not use the context logger", message)
		}
		// The zap sink, not the TLS code, adds a call-site stacktrace to error-level records.
		allowed := map[string]bool{"level": true, "ts": true, "logger": true, "msg": true, "contextFixture": true, "stacktrace": record["level"] == "error"}
		for field, want := range fields {
			allowed[field] = true
			if record[field] != want {
				test.Errorf("diagnostic %q field %q changed", message, field)
			}
		}
		for key := range record {
			if !allowed[key] {
				test.Errorf("diagnostic %q added field %q", message, key)
			}
		}
	}
	for message := range wantFields {
		if seen[message] != 1 {
			test.Errorf("context-scoped diagnostic %q emitted %d times, want 1", message, seen[message])
		}
	}
	for _, sensitive := range []string{"https://", "SYNTHETIC_HOST", "token=", "SYNTHETIC_QUERY", "SYNTHETIC_BODY"} {
		if strings.Contains(output.String(), sensitive) {
			test.Errorf("context-scoped diagnostics leaked %q", sensitive)
		}
	}
}

func TestTLSFallbackDiagnostics(test *testing.T) {
	testCases := []struct {
		name   string
		err    error
		reason string
	}{
		{name: "deadline", err: context.DeadlineExceeded, reason: "timeout"},
		{name: "cancelled", err: fmt.Errorf("SYNTHETIC_BODY: %w", context.Canceled), reason: "cancelled"},
		{name: "api timeout", err: apierrors.NewTimeoutError("SYNTHETIC_BODY", 1), reason: "timeout"},
		{name: "server timeout", err: &apierrors.StatusError{ErrStatus: metav1.Status{Reason: metav1.StatusReasonServerTimeout, Message: "SYNTHETIC_BODY"}}, reason: "timeout"},
		{name: "forbidden", err: &apierrors.StatusError{ErrStatus: metav1.Status{Reason: metav1.StatusReasonForbidden, Message: "SYNTHETIC_BODY"}}, reason: "forbidden"},
		{name: "unauthorized", err: apierrors.NewUnauthorized("SYNTHETIC_BODY"), reason: "unauthorized"},
		{name: "not found", err: &apierrors.StatusError{ErrStatus: metav1.Status{Reason: metav1.StatusReasonNotFound, Message: "SYNTHETIC_BODY"}}, reason: "not-found"},
		{name: "transport", err: &url.Error{Op: "Get", URL: "https://SYNTHETIC_HOST.invalid/apis?token=SYNTHETIC_QUERY", Err: errors.New("SYNTHETIC_BODY")}, reason: "transport"},
		{name: "wrapped transport timeout", err: &url.Error{Op: "Get", URL: "https://SYNTHETIC_HOST.invalid/apis?token=SYNTHETIC_QUERY", Err: fmt.Errorf("SYNTHETIC_BODY: %w", context.DeadlineExceeded)}, reason: "timeout"},
		{name: "arbitrary API reason", err: &apierrors.StatusError{ErrStatus: metav1.Status{Reason: metav1.StatusReason("SYNTHETIC_REASON"), Message: "https://SYNTHETIC_HOST.invalid/apis?token=SYNTHETIC_QUERY SYNTHETIC_BODY"}}, reason: "other"},
		{name: "other", err: errors.New("SYNTHETIC_BODY"), reason: "other"},
	}
	if os.Getenv("NE2740_LOG_FIXTURE") == "1" {
		ctrl.SetLogger(zap.New(zap.WriteTo(os.Stdout)))
		for _, testCase := range testCases {
			test.Run(testCase.name, func(test *testing.T) {
				if reason := tlsProfileReadErrorReason(testCase.err); reason != testCase.reason {
					test.Fatalf("FIXTURE_ASSERTION:classification[%s]", testCase.name)
				}
				profile := resolveTLSProfile(context.Background(), errorReader{err: testCase.err})
				if profile == nil || !profile.watch || profile.spec != nil || profile.adherence != configv1.TLSAdherencePolicyStrictAllComponents {
					test.Fatalf("FIXTURE_ASSERTION:fallback[%s]", testCase.name)
				}
			})
		}
		if _, err := tlsConfigFromProfile(context.Background(), customTLSProfile("unsupported-fixture")); err != nil {
			test.Fatal("FIXTURE_ASSERTION:conversion")
		}
		apiServer := &configv1.APIServer{ObjectMeta: metav1.ObjectMeta{Name: "cluster"}}
		apiServer.Spec.TLSAdherence = "future-fixture"
		resolveTLSProfile(context.Background(), fake.NewClientBuilder().WithScheme(GetOperatorScheme()).WithObjects(apiServer).Build())
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	command := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestTLSFallbackDiagnostics$")
	command.Env = append(os.Environ(), "NE2740_LOG_FIXTURE=1")
	output, err := command.CombinedOutput()
	if err != nil {
		var fixtureNames []string
		for _, testCase := range testCases {
			fixtureNames = append(fixtureNames, testCase.name)
		}
		test.Fatalf("isolated logging fixture failed: %v; %s", err, tlsLoggingFixtureFailureDiagnostics(output, fixtureNames))
	}
	for _, message := range []string{"unable to fetch APIServer config, using default TLS profile", "skipping unsupported TLS group", "unknown TLS adherence policy, honoring cluster profile"} {
		if !strings.Contains(string(output), message) {
			test.Fatalf("missing diagnostic %q", message)
		}
	}
	for _, testCase := range testCases {
		if !regexp.MustCompile(fmt.Sprintf(`"reason":\s*%q`, testCase.reason)).Match(output) {
			test.Errorf("missing bounded reason %q", testCase.reason)
		}
	}
	for _, sensitive := range []string{"https://", "SYNTHETIC_HOST", "token=", "SYNTHETIC_QUERY", "SYNTHETIC_BODY", "SYNTHETIC_REASON"} {
		if strings.Contains(string(output), sensitive) {
			test.Errorf("fallback diagnostics leaked %q", sensitive)
		}
	}
}

func tlsLoggingFixtureFailureDiagnostics(output []byte, fixtureNames []string) string {
	var diagnostics []string
	for _, check := range []string{"classification", "fallback"} {
		for _, name := range fixtureNames {
			marker := fmt.Sprintf("%s[%s]", check, name)
			if strings.Contains(string(output), "FIXTURE_ASSERTION:"+marker+"\n") {
				diagnostics = append(diagnostics, marker)
			}
		}
	}
	if strings.Contains(string(output), "FIXTURE_ASSERTION:conversion\n") {
		diagnostics = append(diagnostics, "conversion")
	}
	if len(diagnostics) == 0 {
		return "no recognized fixture assertion; output redacted"
	}
	return "fixture assertions: " + strings.Join(diagnostics, ", ")
}

func TestTLSLoggingFixtureFailureDiagnostics(test *testing.T) {
	for _, testCase := range []struct {
		name   string
		output string
		want   string
	}{
		{name: "known assertions with sensitive noise", output: "https://SYNTHETIC_HOST.invalid?token=SYNTHETIC_QUERY SYNTHETIC_BODY\nFIXTURE_ASSERTION:classification[transport]\nFIXTURE_ASSERTION:fallback[forbidden]\nFIXTURE_ASSERTION:conversion\n", want: "fixture assertions: classification[transport], fallback[forbidden], conversion"},
		{name: "unknown output", output: "SYNTHETIC_BODY https://SYNTHETIC_HOST.invalid?token=SYNTHETIC_QUERY\n", want: "no recognized fixture assertion; output redacted"},
		{name: "unknown assertion", output: "FIXTURE_ASSERTION:classification[unknown]\n", want: "no recognized fixture assertion; output redacted"},
		{name: "marker with trailing data", output: "FIXTURE_ASSERTION:classification[transport] token=SYNTHETIC_QUERY\n", want: "no recognized fixture assertion; output redacted"},
	} {
		test.Run(testCase.name, func(test *testing.T) {
			if got := tlsLoggingFixtureFailureDiagnostics([]byte(testCase.output), []string{"transport", "forbidden"}); got != testCase.want {
				test.Error("fixture failure summary differs from safe expectation")
			}
		})
	}
}
