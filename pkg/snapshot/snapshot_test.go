package snapshot_test

import (
	"context"
	"errors"
	"testing"

	. "gopkg.in/check.v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/wrouesnel/finite-resource-proportional-vertical-autoscaler/pkg/apis/v1alpha1"
	"github.com/wrouesnel/finite-resource-proportional-vertical-autoscaler/pkg/proportional"
	"github.com/wrouesnel/finite-resource-proportional-vertical-autoscaler/pkg/snapshot"
)

func Test(t *testing.T) { TestingT(t) }

type SnapshotSuite struct{}

var _ = Suite(&SnapshotSuite{})

var errUnavailable = errors.New("api server unavailable")

func scheme(c *C) *runtime.Scheme {
	s := runtime.NewScheme()
	c.Assert(clientgoscheme.AddToScheme(s), IsNil)
	c.Assert(v1alpha1.AddToScheme(s), IsNil)
	return s
}

func loader(c *C, funcs interceptor.Funcs, objs ...client.Object) *snapshot.Loader {
	reader := fake.NewClientBuilder().WithScheme(scheme(c)).WithObjects(objs...).WithInterceptorFuncs(funcs).Build()
	return &snapshot.Loader{Reader: reader, PolicyName: "default", Entries: proportional.NewEntryCache()}
}

func policy() *v1alpha1.ProportionalResourcePolicy {
	return &v1alpha1.ProportionalResourcePolicy{ObjectMeta: metav1.ObjectMeta{Name: "default"}}
}

func (s *SnapshotSuite) TestMissingPolicyIsNotFound(c *C) {
	_, err := loader(c, interceptor.Funcs{}).Policy(context.Background())
	c.Check(apierrors.IsNotFound(err), Equals, true, Commentf("%v", err))
}

func (s *SnapshotSuite) TestPolicyReadErrorsAreReturned(c *C) {
	l := loader(c, interceptor.Funcs{Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
		return errUnavailable
	}})
	_, err := l.Policy(context.Background())
	c.Check(errors.Is(err, errUnavailable), Equals, true)
	c.Check(err, ErrorMatches, "getting policy default: .*")
}

// failList fails listing nodes, or else pods.
func failList(nodes bool) interceptor.Funcs {
	return interceptor.Funcs{List: func(ctx context.Context, cl client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
		if _, isNodes := list.(*corev1.NodeList); isNodes == nodes {
			return errUnavailable
		}
		return cl.List(ctx, list, opts...)
	}}
}

func (s *SnapshotSuite) TestListErrorsAreReturned(c *C) {
	p := policy()
	for _, tc := range []struct {
		nodes bool
		want  string
	}{
		{true, "listing nodes: .*"},
		{false, "listing pods: .*"},
	} {
		l := loader(c, failList(tc.nodes))
		classifier, err := l.Classifier(p)
		c.Assert(err, IsNil)
		_, err = l.Load(context.Background(), p, classifier)
		c.Check(err, ErrorMatches, tc.want)
	}
}

func (s *SnapshotSuite) TestLoadReadsNodesAndPods(c *C) {
	p := policy()
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-1"}}
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "team", Name: "app", UID: "app"}}
	l := loader(c, interceptor.Funcs{}, p, node, pod)
	read, err := l.Policy(context.Background())
	c.Assert(err, IsNil)
	c.Check(read.Name, Equals, "default")
	classifier, err := l.Classifier(p)
	c.Assert(err, IsNil)

	state, err := l.Load(context.Background(), p, classifier)
	c.Assert(err, IsNil)
	c.Check(state.Nodes, HasLen, 1)
	c.Check(state.Nodes["node-1"].Name, Equals, "node-1")
	c.Assert(state.Pods, HasLen, 1)
	c.Check(state.Pods[0].Pod.Name, Equals, "app")
	c.Check(state.Plan.CountedNodes, Equals, 1)
	l.Prune(state)
}
