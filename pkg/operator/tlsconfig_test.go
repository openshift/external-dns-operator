package operator

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"reflect"
	"testing"

	configv1 "github.com/openshift/api/config/v1"
	libgocrypto "github.com/openshift/library-go/pkg/crypto"
)

func TestTLSConfigFromProfile(test *testing.T) {
	test.Parallel()
	defaults, err := tlsConfigFromProfile(context.Background(), nil)
	if err != nil {
		test.Fatal(err)
	}
	if defaults.MinVersion != tls.VersionTLS12 {
		test.Fatalf("default minimum version=%d, want TLS 1.2", defaults.MinVersion)
	}
	for _, profileType := range []configv1.TLSProfileType{configv1.TLSProfileIntermediateType, "unknown", configv1.TLSProfileCustomType, ""} {
		test.Run(string(profileType), func(test *testing.T) {
			test.Parallel()
			config, err := tlsConfigFromProfile(context.Background(), &configv1.TLSSecurityProfile{Type: profileType})
			if err != nil || config.MinVersion != defaults.MinVersion || !reflect.DeepEqual(config.CipherSuites, defaults.CipherSuites) || !reflect.DeepEqual(config.CurvePreferences, defaults.CurvePreferences) {
				test.Fatalf("fallback differs: config=%+v err=%v", config, err)
			}
		})
	}
	for _, testCase := range []struct {
		name    string
		profile *configv1.TLSSecurityProfile
		version uint16
		curves  []tls.CurveID
	}{
		{name: "old", profile: &configv1.TLSSecurityProfile{Type: configv1.TLSProfileOldType}, version: tls.VersionTLS10, curves: defaults.CurvePreferences},
		{name: "intermediate", profile: &configv1.TLSSecurityProfile{Type: configv1.TLSProfileIntermediateType}, version: tls.VersionTLS12, curves: defaults.CurvePreferences},
		{name: "modern", profile: &configv1.TLSSecurityProfile{Type: configv1.TLSProfileModernType}, version: tls.VersionTLS13, curves: defaults.CurvePreferences},
		{name: "classical", profile: customTLSProfile(configv1.TLSGroupX25519, configv1.TLSGroupSecP256r1, configv1.TLSGroupSecP384r1, configv1.TLSGroupSecP521r1), version: tls.VersionTLS12, curves: []tls.CurveID{tls.X25519, tls.CurveP256, tls.CurveP384, tls.CurveP521}},
		{name: "hybrid", profile: customTLSProfile(configv1.TLSGroupX25519MLKEM768), version: tls.VersionTLS12, curves: []tls.CurveID{tls.X25519MLKEM768}},
		{name: "mixed", profile: customTLSProfile("unknown", configv1.TLSGroupSecP256r1), version: tls.VersionTLS12, curves: []tls.CurveID{tls.CurveP256}},
		{name: "unmapped groups use defaults", profile: customTLSProfile("unknown"), version: tls.VersionTLS12},
		{name: "empty groups use defaults", profile: customTLSProfile(), version: tls.VersionTLS12},
		{name: "duplicate mapped groups", profile: customTLSProfile(configv1.TLSGroupSecP256r1, configv1.TLSGroupSecP256r1), version: tls.VersionTLS12, curves: []tls.CurveID{tls.CurveP256, tls.CurveP256}},
	} {
		test.Run(testCase.name, func(test *testing.T) {
			test.Parallel()
			config, err := tlsConfigFromProfile(context.Background(), testCase.profile)
			if err != nil {
				test.Fatal(err)
			}
			if config.MinVersion != testCase.version || !reflect.DeepEqual(config.CurvePreferences, testCase.curves) {
				test.Fatalf("version=%d curves=%v", config.MinVersion, config.CurvePreferences)
			}
			if spec, named := configv1.TLSProfiles[testCase.profile.Type]; named {
				var expectedCiphers []uint16
				for _, name := range libgocrypto.OpenSSLToIANACipherSuites(spec.Ciphers) {
					if cipher, err := libgocrypto.CipherSuite(name); err == nil {
						expectedCiphers = append(expectedCiphers, cipher)
					}
				}
				expected := libgocrypto.SecureTLSConfig(&tls.Config{CipherSuites: expectedCiphers})
				if !reflect.DeepEqual(config.CipherSuites, expected.CipherSuites) {
					test.Fatalf("explicit named profile ciphers=%v want=%v", config.CipherSuites, expected.CipherSuites)
				}
			}
		})
	}
	test.Run("invalid version", func(test *testing.T) {
		profile := customTLSProfile()
		profile.Custom.MinTLSVersion = "invalid"
		if _, err := tlsConfigFromProfile(context.Background(), profile); err == nil {
			test.Fatal("invalid version accepted")
		}
	})
	for _, ciphers := range [][]string{nil, {"unsupported"}, {"unsupported", "ECDHE-RSA-AES128-GCM-SHA256"}} {
		test.Run(fmt.Sprintf("cipher fallback %d", len(ciphers)), func(test *testing.T) {
			profile := customTLSProfile()
			profile.Custom.Ciphers = ciphers
			config, err := tlsConfigFromProfile(context.Background(), profile)
			if err != nil || len(config.CipherSuites) == 0 {
				test.Fatalf("expected mapped or default ciphers: %v %v", config, err)
			}
			if len(ciphers) == 2 && !reflect.DeepEqual(config.CipherSuites, []uint16{tls.TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256}) {
				test.Fatalf("mapped ciphers=%v", config.CipherSuites)
			}
			if len(ciphers) < 2 && !reflect.DeepEqual(config.CipherSuites, libgocrypto.DefaultCiphers()) {
				test.Fatal("empty conversion did not use exact library-go defaults")
			}
		})
	}
	test.Run("omitted minimum version", func(test *testing.T) {
		profile := customTLSProfile()
		profile.Custom.MinTLSVersion = ""
		config, err := tlsConfigFromProfile(context.Background(), profile)
		if err != nil || config.MinVersion != tls.VersionTLS12 {
			test.Fatalf("minimum version fallback failed: %v", err)
		}
	})
}

func TestApplyTLSPolicyPreservesServerSettings(test *testing.T) {
	test.Parallel()
	policy, err := tlsConfigFromProfile(context.Background(), customTLSProfile(configv1.TLSGroupSecP256r1))
	if err != nil {
		test.Fatal(err)
	}
	config := &tls.Config{NextProtos: []string{"http/1.1"}, ClientAuth: tls.RequireAnyClientCert,
		GetCertificate: func(*tls.ClientHelloInfo) (*tls.Certificate, error) { return nil, errors.New("certificate watcher") }}
	applyTLSPolicy(policy)(config)
	if !reflect.DeepEqual(config.NextProtos, []string{"http/1.1"}) || config.ClientAuth != tls.RequireAnyClientCert || config.GetCertificate == nil {
		test.Fatal("policy overwrote independent server settings")
	}
	config.CurvePreferences[0] = tls.CurveP384
	config.CipherSuites[0] = 0
	if policy.CurvePreferences[0] != tls.CurveP256 || policy.CipherSuites[0] == 0 {
		test.Fatal("TLSOpts shared mutable slices")
	}
}
