package controller

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	argocdapi "github.com/argoproj/argo-cd/v3/pkg/apis/application/v1alpha1"

	api "github.com/argoproj-labs/argocd-image-updater/api/v1alpha1"
	"github.com/argoproj-labs/argocd-image-updater/pkg/argocd"
)

// countingStatusClient counts status subresource updates.
type countingStatusClient struct {
	client.Client
	mu     sync.Mutex
	writes int
}

type countingStatusWriter struct {
	client.SubResourceWriter
	c *countingStatusClient
}

func (c *countingStatusClient) Status() client.StatusWriter {
	return &countingStatusWriter{SubResourceWriter: c.Client.Status(), c: c}
}

func (w *countingStatusWriter) Update(ctx context.Context, obj client.Object, opts ...client.SubResourceUpdateOption) error {
	w.c.mu.Lock()
	w.c.writes++
	w.c.mu.Unlock()
	return w.SubResourceWriter.Update(ctx, obj, opts...)
}

func (c *countingStatusClient) count() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.writes
}

func newStatusWriteTestReconciler(t *testing.T, iu *api.ImageUpdater) (*ImageUpdaterReconciler, *countingStatusClient) {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, api.AddToScheme(scheme))
	require.NoError(t, argocdapi.AddToScheme(scheme))
	base := fake.NewClientBuilder().WithScheme(scheme).WithRuntimeObjects(iu).WithStatusSubresource(&api.ImageUpdater{}).Build()
	cc := &countingStatusClient{Client: base}
	warmed := make(chan struct{})
	close(warmed)
	return &ImageUpdaterReconciler{
		Client:      cc,
		Scheme:      scheme,
		Config:      &ImageUpdaterConfig{CheckInterval: 2 * time.Minute, MaxConcurrentApps: 1},
		CacheWarmed: warmed,
	}, cc
}

func TestReconcile_PeriodicRequeueDoesNotWriteReconcilingStatus(t *testing.T) {
	iu := &api.ImageUpdater{
		ObjectMeta: metav1.ObjectMeta{Name: "iu", Namespace: "default", Generation: 1, Finalizers: []string{ResourcesFinalizerName}},
	}
	r, cc := newStatusWriteTestReconciler(t, iu)
	req := ctrl.Request{NamespacedName: client.ObjectKey{Name: "iu", Namespace: "default"}}
	ctx := context.Background()

	// First reconcile (new CR): Reconciling=True plus the end-of-cycle status.
	_, err := r.Reconcile(ctx, req)
	require.NoError(t, err)
	assert.Equal(t, 2, cc.count(), "first reconcile of a new CR")

	// Periodic requeues with an unchanged spec should only write the
	// end-of-cycle status once per cycle.
	for i := 1; i <= 3; i++ {
		_, err := r.Reconcile(ctx, req)
		require.NoError(t, err)
		assert.Equal(t, 2+i, cc.count(), "periodic requeue %d", i)
	}

	var got api.ImageUpdater
	require.NoError(t, r.Get(ctx, req.NamespacedName, &got))
	cond := findCondition(got.Status.Conditions, ConditionTypeReconciling)
	require.NotNil(t, cond)
	assert.Equal(t, metav1.ConditionFalse, cond.Status)
	assert.Equal(t, int64(1), got.Status.ObservedGeneration)
}

func TestReconcile_SpecChangeWritesReconcilingStatus(t *testing.T) {
	iu := &api.ImageUpdater{
		ObjectMeta: metav1.ObjectMeta{Name: "iu", Namespace: "default", Generation: 1, Finalizers: []string{ResourcesFinalizerName}},
	}
	r, cc := newStatusWriteTestReconciler(t, iu)
	req := ctrl.Request{NamespacedName: client.ObjectKey{Name: "iu", Namespace: "default"}}
	ctx := context.Background()

	_, err := r.Reconcile(ctx, req)
	require.NoError(t, err)
	before := cc.count()

	var cur api.ImageUpdater
	require.NoError(t, r.Get(ctx, req.NamespacedName, &cur))
	cur.Generation = 2
	require.NoError(t, r.Update(ctx, &cur))

	_, err = r.Reconcile(ctx, req)
	require.NoError(t, err)
	assert.Equal(t, before+2, cc.count(), "reconcile after a spec change")
}

func TestUpdateStatusAfterReconcile_SpecChangedDuringCheck(t *testing.T) {
	iu := &api.ImageUpdater{
		ObjectMeta: metav1.ObjectMeta{Name: "iu", Namespace: "default", Generation: 1, Finalizers: []string{ResourcesFinalizerName}},
	}
	r, cc := newStatusWriteTestReconciler(t, iu)
	key := client.ObjectKey{Name: "iu", Namespace: "default"}
	ctx := context.Background()

	var processed api.ImageUpdater
	require.NoError(t, r.Get(ctx, key, &processed))

	// The spec changes while the check of generation 1 is running.
	var cur api.ImageUpdater
	require.NoError(t, r.Get(ctx, key, &cur))
	cur.Generation = 2
	require.NoError(t, r.Update(ctx, &cur))

	require.NoError(t, r.updateStatusAfterReconcile(ctx, &processed, argocd.ImageUpdaterResult{}, nil))

	var got api.ImageUpdater
	require.NoError(t, r.Get(ctx, key, &got))
	assert.Equal(t, int64(2), got.Generation)
	assert.Equal(t, int64(1), got.Status.ObservedGeneration)
	cond := findCondition(got.Status.Conditions, ConditionTypeReady)
	require.NotNil(t, cond)
	assert.Equal(t, int64(1), cond.ObservedGeneration)

	// The next check is the first one for generation 2, so it reports Reconciling=True.
	before := cc.count()
	_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key})
	require.NoError(t, err)
	assert.Equal(t, before+2, cc.count(), "first reconcile of the changed spec")
}
