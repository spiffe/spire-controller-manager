package spireentry

import (
	"context"
	"errors"
	"regexp"
	"strings"
	"testing"

	"github.com/spiffe/go-spiffe/v2/spiffeid"
	spirev1alpha1 "github.com/spiffe/spire-controller-manager/api/v1alpha1"
	"github.com/spiffe/spire-controller-manager/pkg/metrics"
	"github.com/spiffe/spire-controller-manager/pkg/spireapi"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestMakeEntryKey(t *testing.T) {
	id1 := spiffeid.RequireFromString("spiffe://domain.test/1")
	id2 := spiffeid.RequireFromString("spiffe://domain.test/2")
	sAABB := []spireapi.Selector{{Type: "A", Value: "A"}, {Type: "B", Value: "B"}}
	sBBAA := []spireapi.Selector{{Type: "B", Value: "B"}, {Type: "A", Value: "A"}}
	sAAAC := []spireapi.Selector{{Type: "A", Value: "A"}, {Type: "A", Value: "C"}}

	t.Run("same tuple yields same key", func(t *testing.T) {
		a := spireapi.Entry{ID: "A", ParentID: id1, SPIFFEID: id2, Selectors: sAABB}
		b := spireapi.Entry{ID: "B", ParentID: id1, SPIFFEID: id2, Selectors: sAABB}
		require.Equal(t, makeEntryKey(a), makeEntryKey(b))
	})

	t.Run("selector order does not matter", func(t *testing.T) {
		a := spireapi.Entry{ID: "A", ParentID: id1, SPIFFEID: id2, Selectors: sAABB}
		b := spireapi.Entry{ID: "B", ParentID: id1, SPIFFEID: id2, Selectors: sBBAA}
		require.Equal(t, makeEntryKey(a), makeEntryKey(b))
	})

	t.Run("parent ID changes key", func(t *testing.T) {
		a := spireapi.Entry{ID: "A", ParentID: id1, SPIFFEID: id2, Selectors: sAABB}
		b := spireapi.Entry{ID: "B", ParentID: id2, SPIFFEID: id2, Selectors: sAABB}
		require.NotEqual(t, makeEntryKey(a), makeEntryKey(b))
	})

	t.Run("SPIFFE ID changes key", func(t *testing.T) {
		a := spireapi.Entry{ID: "A", ParentID: id1, SPIFFEID: id2, Selectors: sAABB}
		b := spireapi.Entry{ID: "B", ParentID: id1, SPIFFEID: id1, Selectors: sAABB}
		require.NotEqual(t, makeEntryKey(a), makeEntryKey(b))
	})

	t.Run("Selectors change key", func(t *testing.T) {
		a := spireapi.Entry{ID: "A", ParentID: id1, SPIFFEID: id2, Selectors: sAABB}
		b := spireapi.Entry{ID: "B", ParentID: id1, SPIFFEID: id2, Selectors: sAAAC}
		require.NotEqual(t, makeEntryKey(a), makeEntryKey(b))
	})

	t.Run("TTL has no impact", func(t *testing.T) {
		a := spireapi.Entry{ID: "A", ParentID: id1, SPIFFEID: id2, Selectors: sAABB, X509SVIDTTL: 1}
		b := spireapi.Entry{ID: "B", ParentID: id1, SPIFFEID: id2, Selectors: sAABB, X509SVIDTTL: 2}
		require.Equal(t, makeEntryKey(a), makeEntryKey(b))
	})

	t.Run("FederatesWith has no impact", func(t *testing.T) {
		a := spireapi.Entry{ID: "A", ParentID: id1, SPIFFEID: id2, Selectors: sAABB, FederatesWith: []spiffeid.TrustDomain{spiffeid.RequireTrustDomainFromString("domaina")}}
		b := spireapi.Entry{ID: "B", ParentID: id1, SPIFFEID: id2, Selectors: sAABB, FederatesWith: []spiffeid.TrustDomain{spiffeid.RequireTrustDomainFromString("domainb")}}
		require.Equal(t, makeEntryKey(a), makeEntryKey(b))
	})

	t.Run("Admin has no impact", func(t *testing.T) {
		a := spireapi.Entry{ID: "A", ParentID: id1, SPIFFEID: id2, Selectors: sAABB, Admin: false}
		b := spireapi.Entry{ID: "B", ParentID: id1, SPIFFEID: id2, Selectors: sAABB, Admin: true}
		require.Equal(t, makeEntryKey(a), makeEntryKey(b))
	})

	t.Run("Downstream has no impact", func(t *testing.T) {
		a := spireapi.Entry{ID: "A", ParentID: id1, SPIFFEID: id2, Selectors: sAABB, Downstream: false}
		b := spireapi.Entry{ID: "B", ParentID: id1, SPIFFEID: id2, Selectors: sAABB, Downstream: true}
		require.Equal(t, makeEntryKey(a), makeEntryKey(b))
	})

	t.Run("DNSNames have no impact", func(t *testing.T) {
		a := spireapi.Entry{ID: "A", ParentID: id1, SPIFFEID: id2, Selectors: sAABB, DNSNames: []string{"A"}}
		b := spireapi.Entry{ID: "B", ParentID: id1, SPIFFEID: id2, Selectors: sAABB, DNSNames: []string{"B"}}
		require.Equal(t, makeEntryKey(a), makeEntryKey(b))
	})
}

func TestMakeEntryID(t *testing.T) {
	key := makeEntryKey(spireapi.Entry{
		SPIFFEID: spiffeid.RequireFromString("spiffe://domain.test/workload"),
		ParentID: spiffeid.RequireFromString("spiffe://domain.test/spire/server"),
	})
	require.Len(t, key, 64)

	for _, tt := range []struct {
		name       string
		prefixLen  int // includes the trailing "."
		wantKeyLen int
	}{
		{name: "empty prefix", prefixLen: 0, wantKeyLen: 64},
		{name: "full key fits", prefixLen: 191, wantKeyLen: 64},
		{name: "key shortened to fit", prefixLen: 192, wantKeyLen: 63},
		{name: "longest prefix that fits", prefixLen: 219, wantKeyLen: 36},
		{name: "prefix too long is not shortened", prefixLen: 220, wantKeyLen: 64},
	} {
		t.Run(tt.name, func(t *testing.T) {
			prefix := ""
			if tt.prefixLen > 0 {
				prefix = strings.Repeat("a", tt.prefixLen-1) + "."
			}

			id := makeEntryID(prefix, key)
			require.Len(t, id, tt.prefixLen+tt.wantKeyLen)
			require.True(t, strings.HasPrefix(id, prefix))
			require.Equal(t, string(key[:tt.wantKeyLen]), id[len(prefix):])
			// The ID exceeds SPIRE's limit exactly when the previous
			// prefix + UUID (36 chars) ID would have.
			require.Equal(t, tt.prefixLen+36 > 255, len(id) > 255)
		})
	}
}

func TestFilterJoinTokenEntries(t *testing.T) {
	id1 := spiffeid.RequireFromString("spiffe://domain.test/1")
	id2 := spiffeid.RequireFromString("spiffe://domain.test/2")
	id3 := spiffeid.RequireFromString("spiffe://domain.test/3")
	idJoinToken := spiffeid.RequireFromString("spiffe://domain.test/spire/agent/join_token/717290d1-6e81-40cc-b9c4-1416f8c30cfd")
	s1 := []spireapi.Selector{{Type: "A", Value: "A"}, {Type: "B", Value: "B"}}
	s2 := []spireapi.Selector{{Type: "B", Value: "B"}, {Type: "A", Value: "A"}}
	sJoinToken := []spireapi.Selector{{Type: "spiffe_id", Value: "A"}}

	testCases := []struct {
		name     string
		entries  []spireapi.Entry
		expected []spireapi.Entry
	}{
		{
			name: "no join token entries",
			entries: []spireapi.Entry{
				{ID: "1", ParentID: id1, SPIFFEID: id2, Selectors: s1},
				{ID: "2", ParentID: id1, SPIFFEID: id3, Selectors: s2},
			},
			expected: []spireapi.Entry{
				{ID: "1", ParentID: id1, SPIFFEID: id2, Selectors: s1},
				{ID: "2", ParentID: id1, SPIFFEID: id3, Selectors: s2},
			},
		},
		{
			name: "with join token entries",
			entries: []spireapi.Entry{
				{ID: "1", ParentID: id1, SPIFFEID: id2, Selectors: s1},
				{ID: "2", ParentID: id1, SPIFFEID: id3, Selectors: s2},
				{ID: "3", ParentID: idJoinToken, SPIFFEID: id3, Selectors: sJoinToken},
				{ID: "4", ParentID: idJoinToken, SPIFFEID: id2, Selectors: sJoinToken},
			},
			expected: []spireapi.Entry{
				{ID: "1", ParentID: id1, SPIFFEID: id2, Selectors: s1},
				{ID: "2", ParentID: id1, SPIFFEID: id3, Selectors: s2},
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			actual := filterJoinTokenEntries(tc.entries)
			require.Equal(t, tc.expected, actual)
		})
	}
}

func TestIsCRDNotInstalledErr(t *testing.T) {
	gk := schema.GroupKind{Group: "spire.spiffe.io", Kind: "ClusterStaticEntry"}

	testCases := []struct {
		name     string
		err      error
		expected bool
	}{
		{
			name:     "no kind match error",
			err:      &apimeta.NoKindMatchError{GroupKind: gk},
			expected: true,
		},
		{
			name:     "no resource match error",
			err:      &apimeta.NoResourceMatchError{PartialResource: gk.WithVersion("v1alpha1").GroupVersion().WithResource("clusterstaticentries")},
			expected: true,
		},
		{
			name:     "wrapped no kind match error",
			err:      errors.Join(errors.New("failed to list"), &apimeta.NoKindMatchError{GroupKind: gk}),
			expected: true,
		},
		{
			name:     "unrelated error",
			err:      errors.New("some other failure"),
			expected: false,
		},
		{
			name:     "nil error",
			err:      nil,
			expected: false,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.expected, isCRDNotInstalledErr(tc.err))
		})
	}
}

type fakeEntryClient struct {
	entries  []spireapi.Entry
	created  []spireapi.Entry
	rejected []spireapi.Entry
	updated  []spireapi.Entry
	deleted  []string
}

func (f *fakeEntryClient) ListEntries(_ context.Context) ([]spireapi.Entry, error) {
	return append([]spireapi.Entry(nil), f.entries...), nil
}

func (f *fakeEntryClient) CreateEntries(_ context.Context, entries []spireapi.Entry) ([]spireapi.Status, error) {
	statuses := make([]spireapi.Status, len(entries))
	for i, e := range entries {
		// Mimic the SPIRE datastore, which rejects entry IDs over 255 chars.
		if len(e.ID) > 255 {
			f.rejected = append(f.rejected, e)
			statuses[i] = spireapi.Status{
				Code:    codes.InvalidArgument,
				Message: "failed to create entry: datastore-validation: invalid registration entry: entry ID too long",
			}
			continue
		}
		f.entries = append(f.entries, e)
		f.created = append(f.created, e)
		statuses[i] = spireapi.Status{Code: codes.OK}
	}
	return statuses, nil
}

func (f *fakeEntryClient) UpdateEntries(_ context.Context, entries []spireapi.Entry) ([]spireapi.Status, error) {
	statuses := make([]spireapi.Status, len(entries))
	for i, updated := range entries {
		for j := range f.entries {
			if f.entries[j].ID == updated.ID {
				f.entries[j] = updated
				break
			}
		}
		f.updated = append(f.updated, updated)
		statuses[i] = spireapi.Status{Code: codes.OK}
	}
	return statuses, nil
}

func (f *fakeEntryClient) DeleteEntries(_ context.Context, entryIDs []string) ([]spireapi.Status, error) {
	statuses := make([]spireapi.Status, len(entryIDs))
	for i, id := range entryIDs {
		f.deleted = append(f.deleted, id)
		statuses[i] = spireapi.Status{Code: codes.OK}
	}
	return statuses, nil
}

func (f *fakeEntryClient) GetUnsupportedFields(_ context.Context, _ string) (map[spireapi.Field]struct{}, error) {
	return map[spireapi.Field]struct{}{}, nil
}

func TestReconcileDeterministicHashEntryIDs(t *testing.T) {
	validIDRe := regexp.MustCompile(`^[0-9A-Za-z._-]+$`)
	scheme := runtime.NewScheme()
	require.NoError(t, spirev1alpha1.AddToScheme(scheme))

	td := spiffeid.RequireTrustDomainFromString("domain.test")
	staticEntries := []runtime.Object{
		&spirev1alpha1.ClusterStaticEntry{
			ObjectMeta: metav1.ObjectMeta{Name: "app-ns-a"},
			Spec: spirev1alpha1.ClusterStaticEntrySpec{
				SPIFFEID:  "spiffe://domain.test/ns/test-ns/sa/app",
				ParentID:  "spiffe://domain.test/spire/server",
				Selectors: []string{"k8s:ns:test-ns", "k8s:sa:app"},
				DNSNames:  []string{"app.test-ns.svc"},
			},
		},
		&spirev1alpha1.ClusterStaticEntry{
			ObjectMeta: metav1.ObjectMeta{Name: "app-diff-selector"},
			Spec: spirev1alpha1.ClusterStaticEntrySpec{
				SPIFFEID:  "spiffe://domain.test/ns/test-ns/sa/app",
				ParentID:  "spiffe://domain.test/spire/server",
				Selectors: []string{"k8s:ns:test-ns", "k8s:sa:app", "k8s:pod-label:role:canary"},
			},
		},
		&spirev1alpha1.ClusterStaticEntry{
			ObjectMeta: metav1.ObjectMeta{Name: "app-diff-parent"},
			Spec: spirev1alpha1.ClusterStaticEntrySpec{
				SPIFFEID:  "spiffe://domain.test/ns/test-ns/sa/app",
				ParentID:  "spiffe://domain.test/spire/agent/other",
				Selectors: []string{"k8s:ns:test-ns", "k8s:sa:app"},
			},
		},
	}

	newReconciler := func(entryClient spireapi.EntryClient, prefix string, objs ...runtime.Object) *entryReconciler {
		k8sClient := fake.NewClientBuilder().
			WithScheme(scheme).
			WithRuntimeObjects(objs...).
			WithStatusSubresource(&spirev1alpha1.ClusterStaticEntry{}).
			Build()
		return &entryReconciler{
			config: ReconcilerConfig{
				TrustDomain:    td,
				EntryClient:    entryClient,
				K8sClient:      k8sClient,
				WatchClassless: true,
				EntryIDPrefix:  prefix,
				Reconcile: spirev1alpha1.ReconcileConfig{
					ClusterStaticEntries: true,
				},
			},
			promCounter: metrics.PromCounters,
		}
	}

	t.Run("prefixed entries are deterministic across reconcilers and preserve ID on update", func(t *testing.T) {
		const prefix = "my-prefix."
		clientA := &fakeEntryClient{}
		clientB := &fakeEntryClient{}
		recA := newReconciler(clientA, prefix, staticEntries...)
		recB := newReconciler(clientB, prefix, staticEntries...)

		recA.reconcile(context.Background())
		recB.reconcile(context.Background())

		require.Len(t, clientA.created, 3)
		require.Len(t, clientB.created, 3)

		idsA := map[entryKey]string{}
		idsB := map[entryKey]string{}
		seenA := map[string]struct{}{}
		for _, e := range clientA.created {
			require.Equal(t, prefix+string(makeEntryKey(e)), e.ID)
			require.Regexp(t, validIDRe, e.ID)
			idsA[makeEntryKey(e)] = e.ID
			seenA[e.ID] = struct{}{}
		}
		for _, e := range clientB.created {
			idsB[makeEntryKey(e)] = e.ID
		}

		require.Len(t, seenA, 3)
		require.Equal(t, idsA, idsB)

		updatedObj := staticEntries[0].(*spirev1alpha1.ClusterStaticEntry).DeepCopy()
		updatedObj.Spec.DNSNames = []string{"app.test-ns.svc", "app-v2.test-ns.svc"}
		clientA.created = nil
		clientA.updated = nil
		clientA.deleted = nil
		recUpdate := newReconciler(clientA, prefix, updatedObj, staticEntries[1], staticEntries[2])
		recUpdate.reconcile(context.Background())

		require.Empty(t, clientA.created)
		require.Empty(t, clientA.deleted)
		require.Len(t, clientA.updated, 1)
		require.Equal(t, idsA[makeEntryKey(clientA.updated[0])], clientA.updated[0].ID)
		require.Equal(t, []string{"app.test-ns.svc", "app-v2.test-ns.svc"}, clientA.updated[0].DNSNames)
	})

	t.Run("empty prefix uses 64-char sha256 entry key", func(t *testing.T) {
		client := &fakeEntryClient{}
		rec := newReconciler(client, "", staticEntries[0])
		rec.reconcile(context.Background())

		require.Len(t, client.created, 1)
		e := client.created[0]
		require.Equal(t, string(makeEntryKey(e)), e.ID)
		require.Len(t, e.ID, 64)
		require.Regexp(t, validIDRe, e.ID)
	})

	t.Run("longest prefix that fits creates distinct 255-char entry IDs", func(t *testing.T) {
		prefix := strings.Repeat("a", 218) + "."
		client := &fakeEntryClient{}
		rec := newReconciler(client, prefix, staticEntries...)
		rec.reconcile(context.Background())

		require.Empty(t, client.rejected)
		require.Len(t, client.created, 3)
		seen := map[string]struct{}{}
		for _, e := range client.created {
			require.Len(t, e.ID, 255)
			require.True(t, strings.HasPrefix(e.ID, prefix))
			require.Equal(t, string(makeEntryKey(e)[:36]), e.ID[len(prefix):])
			require.Regexp(t, validIDRe, e.ID)
			seen[e.ID] = struct{}{}
		}
		require.Len(t, seen, 3)
	})

	t.Run("prefix too long for SPIRE fails to create entries as before", func(t *testing.T) {
		prefix := strings.Repeat("a", 219) + "."
		client := &fakeEntryClient{}
		rec := newReconciler(client, prefix, staticEntries...)
		rec.reconcile(context.Background())

		require.Empty(t, client.created)
		require.Len(t, client.rejected, 3)
		for _, e := range client.rejected {
			require.Equal(t, prefix+string(makeEntryKey(e)), e.ID)
		}
	})
}
