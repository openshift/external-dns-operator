package operator

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"time"

	configv1 "github.com/openshift/api/config/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const apiServerGetTimeout = 10 * time.Second

type tlsProfile struct {
	spec      *configv1.TLSSecurityProfile
	adherence configv1.TLSAdherencePolicy
	watch     bool
}

func honorClusterTLSProfile(adherence configv1.TLSAdherencePolicy) bool {
	switch adherence {
	case configv1.TLSAdherencePolicyNoOpinion, configv1.TLSAdherencePolicyLegacyAdheringComponentsOnly:
		return false
	default:
		return true
	}
}

func resolveTLSProfile(ctx context.Context, reader client.Reader) *tlsProfile {
	profile := &tlsProfile{adherence: configv1.TLSAdherencePolicyStrictAllComponents, watch: true}
	getCtx, cancel := context.WithTimeout(ctx, apiServerGetTimeout)
	defer cancel()
	var apiServer configv1.APIServer
	if err := reader.Get(getCtx, types.NamespacedName{Name: "cluster"}, &apiServer); err != nil {
		ctrl.Log.WithName("tls").Error(nil, "unable to fetch APIServer config, using default TLS profile", "reason", tlsProfileReadErrorReason(err))
		return profile
	}
	profile.adherence = apiServer.Spec.TLSAdherence
	if profile.adherence != configv1.TLSAdherencePolicyNoOpinion && profile.adherence != configv1.TLSAdherencePolicyLegacyAdheringComponentsOnly && profile.adherence != configv1.TLSAdherencePolicyStrictAllComponents {
		ctrl.Log.WithName("tls").Info("unknown TLS adherence policy, honoring cluster profile", "adherence", profile.adherence)
	}
	if honorClusterTLSProfile(profile.adherence) {
		profile.spec = apiServer.Spec.TLSSecurityProfile.DeepCopy()
	} else {
		mode := "NoOpinion"
		if profile.adherence == configv1.TLSAdherencePolicyLegacyAdheringComponentsOnly {
			mode = "LegacyAdheringComponentsOnly"
		}
		ctrl.LoggerFrom(ctx).WithName("tls").Info("cluster TLS profile is not honored, using default TLS profile", "adherence", mode, "profile", defaultTLSProfileType)
	}
	return profile
}

func tlsProfileReadErrorReason(err error) string {
	switch {
	case errors.Is(err, context.DeadlineExceeded), apierrors.IsTimeout(err), apierrors.IsServerTimeout(err):
		return "timeout"
	case errors.Is(err, context.Canceled):
		return "cancelled"
	case apierrors.IsForbidden(err):
		return "forbidden"
	case apierrors.IsUnauthorized(err):
		return "unauthorized"
	case apierrors.IsNotFound(err):
		return "not-found"
	}
	var transportError *url.Error
	if errors.As(err, &transportError) {
		return "transport"
	}
	return "other"
}

func loadTLSProfile(ctx context.Context, config *rest.Config, isOpenShift bool) (*tlsProfile, error) {
	if !isOpenShift {
		return &tlsProfile{}, nil
	}
	boundedConfig := rest.CopyConfig(config)
	boundedConfig.Timeout = apiServerGetTimeout
	discoveryClient, err := discovery.NewDiscoveryClientForConfig(boundedConfig)
	if err != nil {
		return nil, fmt.Errorf("create TLS discovery client: %s", tlsProfileReadErrorReason(err))
	}
	served, err := apiServerAPIServed(ctx, discoveryClient.RESTClient())
	if err != nil {
		return nil, fmt.Errorf("discover APIServer resource: %s", tlsProfileReadErrorReason(err))
	}
	if !served {
		ctrl.LoggerFrom(ctx).WithName("tls").Info("APIServer config API is not served, using default TLS profile", "profile", defaultTLSProfileType)
		return &tlsProfile{}, nil
	}
	mapper := meta.NewDefaultRESTMapper([]schema.GroupVersion{configv1.GroupVersion})
	mapper.Add(configv1.GroupVersion.WithKind("APIServer"), meta.RESTScopeRoot)
	reader, err := client.New(boundedConfig, client.Options{Scheme: GetOperatorScheme(), Mapper: mapper})
	if err != nil {
		return nil, fmt.Errorf("create TLS config client: %w", err)
	}
	return resolveTLSProfile(ctx, reader), nil
}

func apiServerAPIServed(ctx context.Context, restClient rest.Interface) (bool, error) {
	discoveryCtx, cancel := context.WithTimeout(ctx, apiServerGetTimeout)
	defer cancel()
	var resources metav1.APIResourceList
	if err := restClient.Get().AbsPath("/apis/" + configv1.GroupVersion.String()).Do(discoveryCtx).Into(&resources); err != nil {
		if apierrors.IsNotFound(err) || meta.IsNoMatchError(err) {
			return false, nil
		}
		return false, err
	}
	for _, resource := range resources.APIResources {
		if resource.Kind == "APIServer" {
			return true, nil
		}
	}
	return false, nil
}
