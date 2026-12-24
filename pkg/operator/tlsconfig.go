package operator

import (
	"context"
	"crypto/tls"
	"fmt"

	configv1 "github.com/openshift/api/config/v1"
	libgocrypto "github.com/openshift/library-go/pkg/crypto"
	ctrl "sigs.k8s.io/controller-runtime"
)

const defaultTLSProfileType = configv1.TLSProfileIntermediateType

var tlsGroupToCurveID = map[configv1.TLSGroup]tls.CurveID{
	configv1.TLSGroupX25519:         tls.X25519,
	configv1.TLSGroupSecP256r1:      tls.CurveP256,
	configv1.TLSGroupSecP384r1:      tls.CurveP384,
	configv1.TLSGroupSecP521r1:      tls.CurveP521,
	configv1.TLSGroupX25519MLKEM768: tls.X25519MLKEM768,
}

func tlsConfigFromProfile(ctx context.Context, profile *configv1.TLSSecurityProfile) (*tls.Config, error) {
	logger := ctrl.LoggerFrom(ctx).WithName("tls")
	profileSpec := configv1.TLSProfiles[defaultTLSProfileType]
	if profile != nil {
		if profile.Type == configv1.TLSProfileCustomType && profile.Custom != nil {
			profileSpec = &profile.Custom.TLSProfileSpec
		} else if named, exists := configv1.TLSProfiles[profile.Type]; exists {
			profileSpec = named
		}
	}
	config := &tls.Config{}
	for _, name := range libgocrypto.OpenSSLToIANACipherSuites(profileSpec.Ciphers) {
		suite, err := libgocrypto.CipherSuite(name)
		if err != nil {
			logger.Info("skipping unsupported TLS cipher", "cipher", name, "error", err)
			continue
		}
		config.CipherSuites = append(config.CipherSuites, suite)
	}
	if profileSpec.MinTLSVersion != "" {
		version, err := libgocrypto.TLSVersion(string(profileSpec.MinTLSVersion))
		if err != nil {
			return nil, fmt.Errorf("invalid TLS version %q: %w", profileSpec.MinTLSVersion, err)
		}
		config.MinVersion = version
	} else {
		config.MinVersion = tls.VersionTLS12
	}
	for _, group := range profileSpec.Groups {
		if curve, exists := tlsGroupToCurveID[group]; exists {
			config.CurvePreferences = append(config.CurvePreferences, curve)
		} else {
			logger.Info("skipping unsupported TLS group", "group", group)
		}
	}
	return libgocrypto.SecureTLSConfig(config), nil
}

func applyTLSPolicy(policy *tls.Config) func(*tls.Config) {
	return func(config *tls.Config) {
		config.MinVersion = policy.MinVersion
		config.CipherSuites = append([]uint16(nil), policy.CipherSuites...)
		config.CurvePreferences = append([]tls.CurveID(nil), policy.CurvePreferences...)
	}
}
