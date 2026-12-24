package operator

import (
	"bytes"
	"context"
	"encoding/json"
	"sync/atomic"
	"testing"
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
	handler      toolscache.ResourceEventHandler
	err          error
	registration *tlsEventRegistration
}

type tlsEventRegistration struct {
	synced atomic.Bool
}

func (registration *tlsEventRegistration) HasSynced() bool {
	return registration.synced.Load()
}

func (informer *tlsEventInformer) AddEventHandler(handler toolscache.ResourceEventHandler) (toolscache.ResourceEventHandlerRegistration, error) {
	if informer.err != nil {
		return nil, informer.err
	}
	informer.handler = handler
	if informer.registration == nil {
		informer.registration = &tlsEventRegistration{}
	}
	return informer.registration, nil
}

type tlsHandlerTrackingCache struct {
	cache.Cache
	registration    toolscache.ResourceEventHandlerRegistration
	afterInitialAdd func()
}

func (shared *tlsHandlerTrackingCache) GetInformer(ctx context.Context, object client.Object, options ...cache.InformerGetOption) (cache.Informer, error) {
	informer, err := shared.Cache.GetInformer(ctx, object, options...)
	if err != nil {
		return nil, err
	}
	return &tlsHandlerTrackingInformer{Informer: informer, registration: &shared.registration, afterInitialAdd: shared.afterInitialAdd}, nil
}

type tlsHandlerTrackingInformer struct {
	cache.Informer
	registration    *toolscache.ResourceEventHandlerRegistration
	afterInitialAdd func()
}

func (informer *tlsHandlerTrackingInformer) AddEventHandler(handler toolscache.ResourceEventHandler) (toolscache.ResourceEventHandlerRegistration, error) {
	if informer.afterInitialAdd != nil {
		original := handler
		handler = toolscache.ResourceEventHandlerDetailedFuncs{
			AddFunc: func(object interface{}, initial bool) {
				original.OnAdd(object, initial)
				if initial {
					informer.afterInitialAdd()
				}
			},
			UpdateFunc: original.OnUpdate,
			DeleteFunc: original.OnDelete,
		}
	}
	registration, err := informer.Informer.AddEventHandler(handler)
	if err == nil {
		*informer.registration = registration
	}
	return registration, err
}

// decodeTLSLogRecords parses structured JSON-lines log output, failing on any unstructured line.
func decodeTLSLogRecords(test *testing.T, output []byte) []map[string]any {
	test.Helper()
	var records []map[string]any
	for _, line := range bytes.Split(bytes.TrimSpace(output), []byte("\n")) {
		var record map[string]any
		if err := json.Unmarshal(line, &record); err != nil {
			test.Fatal("TLS diagnostic was not structured")
		}
		records = append(records, record)
	}
	return records
}

// tlsLogMessages returns the messages of decoded log records in emission order.
func tlsLogMessages(records []map[string]any) []string {
	messages := make([]string, 0, len(records))
	for _, record := range records {
		message, _ := record["msg"].(string)
		messages = append(messages, message)
	}
	return messages
}
