package operator

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"reflect"

	configv1 "github.com/openshift/api/config/v1"
	toolscache "k8s.io/client-go/tools/cache"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
)

func shouldRestart(observed *configv1.APIServer, baseline *tlsProfile) bool {
	honor := honorClusterTLSProfile(observed.Spec.TLSAdherence)
	return honor != honorClusterTLSProfile(baseline.adherence) ||
		(honor && !reflect.DeepEqual(observed.Spec.TLSSecurityProfile, baseline.spec))
}

func setupTLSProfileWatch(ctx context.Context, sharedCache cache.Cache, cancel context.CancelFunc, initial *tlsProfile) (healthz.Checker, error) {
	if !initial.watch {
		return nil, nil
	}
	informer, err := sharedCache.GetInformer(ctx, &configv1.APIServer{})
	if err != nil {
		return nil, fmt.Errorf("get APIServer informer: %w", err)
	}
	handle := func(object interface{}) {
		defer func() {
			if recover() != nil {
				ctrl.LoggerFrom(ctx).WithName("tls").Error(nil, "recovered panic in TLS profile observer; event processing may be incomplete")
			}
		}()
		apiServer, ok := object.(*configv1.APIServer)
		if !ok || apiServer == nil || apiServer.Name != "cluster" {
			return
		}
		if shouldRestart(apiServer, initial) {
			ctrl.LoggerFrom(ctx).WithName("tls").Info("cluster TLS configuration changed, shutting down to re-apply it",
				"oldAdherence", initial.adherence, "newAdherence", apiServer.Spec.TLSAdherence)
			cancel()
		}
	}
	registration, err := informer.AddEventHandler(toolscache.ResourceEventHandlerFuncs{
		AddFunc: handle,
		UpdateFunc: func(_, newObject interface{}) {
			handle(newObject)
		},
	})
	if err != nil {
		return nil, fmt.Errorf("register APIServer handler: %w", err)
	}
	return func(_ *http.Request) error {
		if !registration.HasSynced() {
			return errors.New("TLS profile observer initial events have not synced")
		}
		return nil
	}, nil
}
