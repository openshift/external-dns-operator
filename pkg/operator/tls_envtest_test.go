package operator

import (
	"context"
	"os"
	"sync"
	"testing"
	"time"

	configv1 "github.com/openshift/api/config/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/rest"
	toolscache "k8s.io/client-go/tools/cache"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
)

func TestTLSObserverEnvtest(test *testing.T) {
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		test.Skip("KUBEBUILDER_ASSETS is unset; run make test to provision envtest binaries")
	}
	environment := &envtest.Environment{UseExistingCluster: ptr.To(false), CRDs: []*apiextensionsv1.CustomResourceDefinition{{
		ObjectMeta: metav1.ObjectMeta{Name: "apiservers.config.openshift.io"},
		Spec: apiextensionsv1.CustomResourceDefinitionSpec{
			Group: configv1.GroupName, Scope: apiextensionsv1.ClusterScoped,
			Names: apiextensionsv1.CustomResourceDefinitionNames{Plural: "apiservers", Singular: "apiserver", Kind: "APIServer", ListKind: "APIServerList"},
			Versions: []apiextensionsv1.CustomResourceDefinitionVersion{{Name: "v1", Served: true, Storage: true,
				Schema: &apiextensionsv1.CustomResourceValidation{OpenAPIV3Schema: &apiextensionsv1.JSONSchemaProps{Type: "object", XPreserveUnknownFields: ptr.To(true)}}}},
		},
	}}}
	config, err := environment.Start()
	if err != nil {
		test.Fatal(err)
	}
	test.Cleanup(func() {
		if err := environment.Stop(); err != nil {
			test.Error(err)
		}
	})
	apiClient, err := client.New(config, client.Options{Scheme: GetOperatorScheme()})
	if err != nil {
		test.Fatal(err)
	}
	apiServer := &configv1.APIServer{ObjectMeta: metav1.ObjectMeta{Name: "cluster"}}
	apiServer.Spec.TLSAdherence = configv1.TLSAdherencePolicyStrictAllComponents
	apiServer.Spec.TLSSecurityProfile = customTLSProfile(configv1.TLSGroupSecP256r1)
	if err := apiClient.Create(context.Background(), apiServer); err != nil {
		test.Fatal(err)
	}
	test.Run("default discovery permissions", func(test *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		serviceAccountConfig := rest.CopyConfig(config)
		serviceAccountConfig.Impersonate = rest.ImpersonationConfig{
			UserName: "system:serviceaccount:tls-rbac-fixture:external-dns-operator",
			Groups:   []string{"system:serviceaccounts", "system:serviceaccounts:tls-rbac-fixture", "system:authenticated"},
		}
		discoveryClient, err := discovery.NewDiscoveryClientForConfig(serviceAccountConfig)
		if err != nil {
			test.Fatal(err)
		}
		served, err := apiServerAPIServed(ctx, discoveryClient.RESTClient())
		if err != nil || !served {
			test.Fatal("default authenticated discovery permissions did not allow the targeted resource lookup")
		}
		reader, err := client.New(serviceAccountConfig, client.Options{Scheme: GetOperatorScheme()})
		if err != nil {
			test.Fatal(err)
		}
		if err := reader.Get(ctx, client.ObjectKey{Name: "cluster"}, &configv1.APIServer{}); !apierrors.IsForbidden(err) {
			test.Fatal("discovery permission unexpectedly granted singleton resource access")
		}
		profile, err := loadTLSProfile(ctx, serviceAccountConfig, true)
		if err != nil || profile == nil || !profile.watch || profile.spec != nil || profile.adherence != configv1.TLSAdherencePolicyStrictAllComponents {
			test.Fatal("singleton read denial was conflated with discovery denial")
		}
	})
	for _, initialGap := range []bool{true, false} {
		name := "Update"
		if initialGap {
			name = "initial Add"
		}
		test.Run(name, func(test *testing.T) {
			operationCtx, stopOperations := context.WithTimeout(context.Background(), 15*time.Second)
			defer stopOperations()
			ctx, cancel := context.WithCancel(operationCtx)
			defer cancel()
			initial, err := loadTLSProfile(ctx, config, true)
			if err != nil {
				test.Fatal(err)
			}
			if initialGap {
				initial.spec = nil
			}
			shared, err := cache.New(config, cache.Options{Scheme: GetOperatorScheme()})
			if err != nil {
				test.Fatal(err)
			}
			tracked := &tlsHandlerTrackingCache{Cache: shared}
			initialAddProcessed := make(chan struct{})
			allowCompletion := make(chan struct{})
			releaseInitialAdd := sync.OnceFunc(func() { close(allowCompletion) })
			defer releaseInitialAdd()
			if !initialGap {
				tracked.afterInitialAdd = func() {
					close(initialAddProcessed)
					<-allowCompletion
				}
			}
			ready, err := setupTLSProfileWatch(ctx, tracked, cancel, initial)
			if err != nil {
				test.Fatal(err)
			}
			if tracked.registration == nil {
				test.Fatal("observer did not register an event handler")
			}
			if ctx.Err() != nil {
				test.Fatal("registration before cache Start blocked or cancelled")
			}
			if ready == nil || ready(nil) == nil {
				test.Fatal("TLS readiness passed before the registered handler synced")
			}
			finished := make(chan error, 1)
			go func() { finished <- shared.Start(ctx) }()
			if !initialGap {
				select {
				case <-initialAddProcessed:
				case <-operationCtx.Done():
					test.Fatal("initial Add did not reach the registered handler")
				}
				informer, err := shared.GetInformer(operationCtx, &configv1.APIServer{})
				if err != nil || !informer.HasSynced() {
					test.Fatal("informer store did not sync before handler completion")
				}
				if tracked.registration.HasSynced() || ready(nil) == nil {
					test.Fatal("readiness used informer-only sync while the initial handler was incomplete")
				}
				releaseInitialAdd()
				if !toolscache.WaitForCacheSync(ctx.Done(), tracked.registration.HasSynced) {
					test.Fatal("unchanged initial Add handler did not finish without cancellation")
				}
				if ctx.Err() != nil {
					test.Fatal("unchanged initial Add cancelled the manager before Update")
				}
				if err := ready(nil); err != nil {
					test.Fatal("TLS readiness failed after the registered initial Add completed")
				}
				apiServer.Spec.TLSSecurityProfile = customTLSProfile(configv1.TLSGroupSecP384r1)
				if err := apiClient.Update(operationCtx, apiServer); err != nil {
					test.Fatal(err)
				}
			}
			if err := <-finished; err != nil || ctx.Err() != context.Canceled {
				test.Fatalf("cache shutdown=%v context=%v", err, ctx.Err())
			}
		})
	}
}
