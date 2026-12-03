package spireentry

import (
	"context"
	"testing"
	"time"

	"github.com/spiffe/go-spiffe/v2/spiffeid"
	spirev1alpha1 "github.com/spiffe/spire-controller-manager/api/v1alpha1"
	"github.com/spiffe/spire-controller-manager/pkg/spireapi"
	"github.com/spiffe/spire-controller-manager/pkg/test/k8stest"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

type fakeEntryClient struct {
	listed  []spireapi.Entry
	created []spireapi.Entry
	updated []spireapi.Entry
	deleted []string
}

func (c *fakeEntryClient) ListEntries(context.Context) ([]spireapi.Entry, error) {
	return c.listed, nil
}

func (c *fakeEntryClient) CreateEntries(_ context.Context, entries []spireapi.Entry) ([]spireapi.Status, error) {
	c.created = append(c.created, entries...)
	return okStatuses(len(entries)), nil
}

func (c *fakeEntryClient) UpdateEntries(_ context.Context, entries []spireapi.Entry) ([]spireapi.Status, error) {
	c.updated = append(c.updated, entries...)
	return okStatuses(len(entries)), nil
}

func (c *fakeEntryClient) DeleteEntries(_ context.Context, ids []string) ([]spireapi.Status, error) {
	c.deleted = append(c.deleted, ids...)
	return okStatuses(len(ids)), nil
}

func (c *fakeEntryClient) GetUnsupportedFields(context.Context, string) (map[spireapi.Field]struct{}, error) {
	return nil, nil
}

func okStatuses(n int) []spireapi.Status {
	statuses := make([]spireapi.Status, 0, n)
	for i := 0; i < n; i++ {
		statuses = append(statuses, spireapi.Status{Code: codes.OK})
	}
	return statuses
}

func TestClusterStaticEntryStatusSet(t *testing.T) {
	trustDomain := spiffeid.RequireTrustDomainFromString("domain.test")

	newClusterStaticEntry := func() *spirev1alpha1.ClusterStaticEntry {
		return &spirev1alpha1.ClusterStaticEntry{
			ObjectMeta: metav1.ObjectMeta{Name: "static"},
			Spec: spirev1alpha1.ClusterStaticEntrySpec{
				SPIFFEID:    "spiffe://domain.test/workload",
				ParentID:    "spiffe://domain.test/spire/agent/x",
				Selectors:   []string{"static:one"},
				X509SVIDTTL: metav1.Duration{Duration: time.Hour},
			},
		}
	}

	run := func(t *testing.T, listed []spireapi.Entry) spirev1alpha1.ClusterStaticEntryStatus {
		t.Helper()
		obj := newClusterStaticEntry()
		k8sClient := k8stest.NewClientBuilder(t).
			WithStatusSubresource(&spirev1alpha1.ClusterStaticEntry{}).
			WithObjects(obj).
			Build()
		entryClient := &fakeEntryClient{listed: listed}

		r := &entryReconciler{
			config: ReconcilerConfig{
				TrustDomain:    trustDomain,
				K8sClient:      k8sClient,
				EntryClient:    entryClient,
				WatchClassless: true,
				Reconcile:      spirev1alpha1.ReconcileConfig{ClusterStaticEntries: true},
			},
		}
		r.reconcile(context.Background())

		var got spirev1alpha1.ClusterStaticEntry
		require.NoError(t, k8sClient.Get(context.Background(), client.ObjectKey{Name: "static"}, &got))
		return got.Status
	}

	rendered, err := renderStaticEntry(&newClusterStaticEntry().Spec, trustDomain)
	require.NoError(t, err)

	t.Run("entry is created", func(t *testing.T) {
		status := run(t, nil)
		require.True(t, status.Rendered, "rendered should be true")
		require.True(t, status.Set, "set should be true after the entry is created")
	})

	t.Run("entry already exists and is up to date", func(t *testing.T) {
		current := *rendered
		current.ID = "entry-id"
		status := run(t, []spireapi.Entry{current})
		require.True(t, status.Rendered, "rendered should be true")
		require.True(t, status.Set, "set should be true while the entry is on the server")
	})

	t.Run("entry already exists and is outdated", func(t *testing.T) {
		current := *rendered
		current.ID = "entry-id"
		current.X509SVIDTTL = 2 * time.Hour
		status := run(t, []spireapi.Entry{current})
		require.True(t, status.Rendered, "rendered should be true")
		require.True(t, status.Set, "set should be true after the entry is updated")
	})
}
