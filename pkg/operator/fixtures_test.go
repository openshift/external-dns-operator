package operator

import (
	"context"
	"time"

	configv1 "github.com/openshift/api/config/v1"
	toolscache "k8s.io/client-go/tools/cache"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func customTLSProfile(groups ...configv1.TLSGroup) *configv1.TLSSecurityProfile {
	return &configv1.TLSSecurityProfile{
		Type: configv1.TLSProfileCustomType,
		Custom: &configv1.CustomTLSProfile{TLSProfileSpec: configv1.TLSProfileSpec{
			MinTLSVersion: configv1.VersionTLS12,
			Ciphers:       []string{"ECDHE-RSA-AES128-GCM-SHA256"},
			Groups:        groups,
		}},
	}
}

type errorReader struct {
	client.Reader
	err error
}

func (reader errorReader) Get(context.Context, client.ObjectKey, client.Object, ...client.GetOption) error {
	return reader.err
}

type deadlineReader struct {
	client.Reader
	deadline time.Time
}

func (reader *deadlineReader) Get(ctx context.Context, _ client.ObjectKey, _ client.Object, _ ...client.GetOption) error {
	reader.deadline, _ = ctx.Deadline()
	<-ctx.Done()
	return ctx.Err()
}

type tlsInformerCache struct {
	cache.Cache
	informer  cache.Informer
	err       error
	requested bool
}

func (shared *tlsInformerCache) GetInformer(_ context.Context, object client.Object, _ ...cache.InformerGetOption) (cache.Informer, error) {
	_, shared.requested = object.(*configv1.APIServer)
	return shared.informer, shared.err
}

type tlsEventInformer struct {
	cache.Informer
	handler toolscache.ResourceEventHandler
	err     error
}

func (informer *tlsEventInformer) AddEventHandler(handler toolscache.ResourceEventHandler) (toolscache.ResourceEventHandlerRegistration, error) {
	if informer.err != nil {
		return nil, informer.err
	}
	informer.handler = handler
	return nil, nil
}

type tlsHandlerTrackingCache struct {
	cache.Cache
	registration toolscache.ResourceEventHandlerRegistration
}

func (shared *tlsHandlerTrackingCache) GetInformer(ctx context.Context, object client.Object, options ...cache.InformerGetOption) (cache.Informer, error) {
	informer, err := shared.Cache.GetInformer(ctx, object, options...)
	if err != nil {
		return nil, err
	}
	return &tlsHandlerTrackingInformer{Informer: informer, registration: &shared.registration}, nil
}

type tlsHandlerTrackingInformer struct {
	cache.Informer
	registration *toolscache.ResourceEventHandlerRegistration
}

func (informer *tlsHandlerTrackingInformer) AddEventHandler(handler toolscache.ResourceEventHandler) (toolscache.ResourceEventHandlerRegistration, error) {
	registration, err := informer.Informer.AddEventHandler(handler)
	if err == nil {
		*informer.registration = registration
	}
	return registration, err
}
