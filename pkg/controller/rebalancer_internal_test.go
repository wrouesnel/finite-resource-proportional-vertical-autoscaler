package controller

import (
	"context"
	"errors"
	"testing"
	"time"

	. "gopkg.in/check.v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	k8stypes "k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/events"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/event"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/wrouesnel/finite-resource-proportional-vertical-autoscaler/pkg/apis/v1alpha1"
	"github.com/wrouesnel/finite-resource-proportional-vertical-autoscaler/pkg/proportional"
	"github.com/wrouesnel/finite-resource-proportional-vertical-autoscaler/pkg/snapshot"
)

func Test(t *testing.T) { TestingT(t) }

type RebalancerSuite struct{}

var _ = Suite(&RebalancerSuite{})

var (
	errUnavailable = errors.New("api server unavailable")
	now            = time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
)

func newScheme(c *C) *runtime.Scheme {
	s := runtime.NewScheme()
	c.Assert(clientgoscheme.AddToScheme(s), IsNil)
	c.Assert(v1alpha1.AddToScheme(s), IsNil)
	return s
}

func cpu(v string) corev1.ResourceList {
	return corev1.ResourceList{corev1.ResourceCPU: resource.MustParse(v)}
}

// testPolicy shares out the CPU of the cluster with no headroom.
func testPolicy(mutate func(*v1alpha1.ProportionalResourcePolicySpec)) *v1alpha1.ProportionalResourcePolicy {
	p := &v1alpha1.ProportionalResourcePolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "default", Generation: 1},
		Spec: v1alpha1.ProportionalResourcePolicySpec{
			Resources: []v1alpha1.ResourcePoolSpec{{Name: corev1.ResourceCPU, HeadroomPercent: new(int32)}},
		},
	}
	if mutate != nil {
		mutate(&p.Spec)
	}
	return p
}

func testNode(name, allocatable string, features ...string) *corev1.Node {
	return &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Status:     corev1.NodeStatus{Allocatable: cpu(allocatable), DeclaredFeatures: features},
	}
}

// managedPod is a pod admitted with originalCPU which now requests currentCPU.
func managedPod(name, originalCPU, currentCPU string) *corev1.Pod {
	p := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: "team", Name: name, UID: k8stypes.UID("uid-" + name)},
		Spec: corev1.PodSpec{NodeName: "node-1", Containers: []corev1.Container{{
			Name: "main", Resources: corev1.ResourceRequirements{Requests: cpu(originalCPU)},
		}}},
	}
	proportional.SetOriginalResources(p, proportional.RecordOriginalResources(p))
	p.Spec.Containers[0].Resources.Requests = cpu(currentCPU)
	return p
}

// fixture is a rebalancer acting on a fake API server.
type fixture struct {
	rebalancer *Rebalancer
	client     client.Client
	recorder   *events.FakeRecorder
	// resizes are the pods resized, in order, with the CPU they were resized to.
	resizes []string
}

// newFixture builds a rebalancer over objs. funcs intercept the API calls: a resize is applied to
// the pod unless funcs.SubResourcePatch handles it.
func newFixture(c *C, funcs interceptor.Funcs, objs ...client.Object) *fixture {
	f := &fixture{recorder: events.NewFakeRecorder(10)}
	intercepted := funcs.SubResourcePatch
	funcs.SubResourcePatch = func(ctx context.Context, cl client.Client, sub string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
		if intercepted != nil {
			if err := intercepted(ctx, cl, sub, obj, patch, opts...); err != nil {
				return err
			}
		}
		if sub != "resize" {
			return cl.SubResource(sub).Patch(ctx, obj, patch, opts...)
		}
		pod := obj.(*corev1.Pod) //nolint:forcetypeassert // only pods are resized
		f.resizes = append(f.resizes, pod.Name+"="+cpuOfPod(pod))
		return cl.Patch(ctx, obj, patch)
	}
	f.client = fake.NewClientBuilder().
		WithScheme(newScheme(c)).
		WithObjects(objs...).
		WithStatusSubresource(&v1alpha1.ProportionalResourcePolicy{}).
		WithInterceptorFuncs(funcs).
		Build()
	f.rebalancer = &Rebalancer{
		Client:   f.client,
		Loader:   &snapshot.Loader{Reader: f.client, PolicyName: "default", Entries: proportional.NewEntryCache()},
		Recorder: f.recorder,
		Now:      func() time.Time { return now },
	}
	return f
}

// cpuOfPod is the CPU request of the pod's first container, after that of the pod level if it
// has one.
func cpuOfPod(p *corev1.Pod) string {
	q := p.Spec.Containers[0].Resources.Requests[corev1.ResourceCPU]
	if p.Spec.Resources == nil {
		return q.String()
	}
	podLevel := p.Spec.Resources.Requests[corev1.ResourceCPU]
	return podLevel.String() + "/" + q.String()
}

func (f *fixture) reconcile(c *C) (reconcile.Result, error) {
	return f.rebalancer.Reconcile(context.Background(), reconcile.Request{NamespacedName: client.ObjectKey{Name: "default"}})
}

func (f *fixture) policy(c *C) *v1alpha1.ProportionalResourcePolicy {
	p := &v1alpha1.ProportionalResourcePolicy{}
	c.Assert(f.client.Get(context.Background(), client.ObjectKey{Name: "default"}, p), IsNil)
	return p
}

func (f *fixture) pod(c *C, name string) *corev1.Pod {
	p := &corev1.Pod{}
	c.Assert(f.client.Get(context.Background(), client.ObjectKey{Namespace: "team", Name: name}, p), IsNil)
	return p
}

func (f *fixture) readyCondition(c *C) *metav1.Condition {
	cond := meta.FindStatusCondition(f.policy(c).Status.Conditions, ConditionReady)
	c.Assert(cond, NotNil)
	return cond
}

func (s *RebalancerSuite) TestMissingPolicyIsIgnored(c *C) {
	f := newFixture(c, interceptor.Funcs{}, testNode("node-1", "4"))
	result, err := f.reconcile(c)
	c.Check(err, IsNil)
	c.Check(result, Equals, reconcile.Result{})
}

func (s *RebalancerSuite) TestReadErrorsAreRetried(c *C) {
	failGet := interceptor.Funcs{Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
		return errUnavailable
	}}
	failList := interceptor.Funcs{List: func(context.Context, client.WithWatch, client.ObjectList, ...client.ListOption) error {
		return errUnavailable
	}}
	for _, funcs := range []interceptor.Funcs{failGet, failList} {
		_, err := newFixture(c, funcs, testPolicy(nil), testNode("node-1", "4")).reconcile(c)
		c.Check(errors.Is(err, errUnavailable), Equals, true, Commentf("%v", err))
	}
}

func (s *RebalancerSuite) TestInvalidPolicyIsReported(c *C) {
	invalid := testPolicy(func(spec *v1alpha1.ProportionalResourcePolicySpec) { spec.ExcludedNamespaces = []string{"["} })
	f := newFixture(c, interceptor.Funcs{}, invalid, testNode("node-1", "4"), managedPod("app", "1", "1"))
	_, err := f.reconcile(c)
	c.Assert(err, IsNil)
	cond := f.readyCondition(c)
	c.Check(cond.Status, Equals, metav1.ConditionFalse)
	c.Check(cond.Reason, Equals, "InvalidSpec")
	c.Check(f.policy(c).Status.ObservedGeneration, Equals, int64(1))
	c.Check(f.resizes, HasLen, 0)
}

func (s *RebalancerSuite) TestAdmissionOnlyPolicyDoesNotResize(c *C) {
	admissionOnly := testPolicy(func(spec *v1alpha1.ProportionalResourcePolicySpec) {
		spec.Rebalance.Mode = v1alpha1.RebalanceModeDisabled
	})
	f := newFixture(c, interceptor.Funcs{}, admissionOnly, testNode("node-1", "4"), managedPod("app", "1", "1"))
	result, err := f.reconcile(c)
	c.Assert(err, IsNil)
	c.Check(result.RequeueAfter, Equals, resyncPeriod)
	cond := f.readyCondition(c)
	c.Check(cond.Status, Equals, metav1.ConditionTrue)
	c.Check(cond.Reason, Equals, "AdmissionOnly")
	c.Check(f.resizes, HasLen, 0)
	c.Check(f.policy(c).Status.ManagedPods, Equals, int32(1), Commentf("the plan is still reported"))
}

func (s *RebalancerSuite) TestStatusWriteErrorsAreRetried(c *C) {
	failStatus := interceptor.Funcs{SubResourcePatch: func(_ context.Context, _ client.Client, sub string, _ client.Object, _ client.Patch, _ ...client.SubResourcePatchOption) error {
		if sub == "status" {
			return errUnavailable
		}
		return nil
	}}
	_, err := newFixture(c, failStatus, testPolicy(nil), testNode("node-1", "4")).reconcile(c)
	c.Check(errors.Is(err, errUnavailable), Equals, true, Commentf("%v", err))
	c.Check(err, ErrorMatches, "updating policy status: .*")
}

func (s *RebalancerSuite) TestShrinkingPodsAreResizedBeforeGrowingOnes(c *C) {
	// Equal weights share 4 CPUs as 2 and 2: big shrinks from 3, small grows from 1.
	f := newFixture(c, interceptor.Funcs{}, testPolicy(nil), testNode("node-1", "4"),
		managedPod("big", "1", "3"), managedPod("small", "1", "1"))
	result, err := f.reconcile(c)
	c.Assert(err, IsNil)
	c.Check(f.resizes, DeepEquals, []string{"big=2", "small=2"})
	c.Check(result.RequeueAfter, Equals, resyncPeriod)
	c.Check(f.policy(c).Status.LastRebalanceTime.Time.Equal(now), Equals, true)
	c.Check(f.readyCondition(c).Reason, Equals, "Rebalancing")
}

func (s *RebalancerSuite) TestRebalancingWaitsForTheMinimumInterval(c *C) {
	p := testPolicy(nil)
	p.Status.LastRebalanceTime = &metav1.Time{Time: now.Add(-10 * time.Second)}
	f := newFixture(c, interceptor.Funcs{}, p, testNode("node-1", "4"), managedPod("app", "1", "1"))
	result, err := f.reconcile(c)
	c.Assert(err, IsNil)
	c.Check(f.resizes, HasLen, 0)
	c.Check(result.RequeueAfter, Equals, v1alpha1.DefaultMinInterval-10*time.Second)
}

func (s *RebalancerSuite) TestFailedResizesAreReportedAndNotRetriedInThePass(c *C) {
	// big must shrink and small must grow. big's shrink fails, so it isn't grown either; small's
	// growth fails too. Each failure is recorded on its pod.
	failResize := interceptor.Funcs{SubResourcePatch: func(_ context.Context, _ client.Client, sub string, obj client.Object, _ client.Patch, _ ...client.SubResourcePatchOption) error {
		if sub == "resize" {
			return apierrors.NewConflict(schema.GroupResource{Resource: "pods"}, obj.GetName(), errUnavailable)
		}
		return nil
	}}
	f := newFixture(c, failResize, testPolicy(nil), testNode("node-1", "4"),
		managedPod("big", "1", "3"), managedPod("small", "1", "1"))
	_, err := f.reconcile(c)
	c.Assert(err, IsNil)
	c.Check(f.resizes, HasLen, 0)
	c.Check(len(f.recorder.Events), Equals, 2)
	c.Check(<-f.recorder.Events, Matches, "Warning ProportionalResizeFailed Could not resize to proportional share: .*")
	c.Check(f.pod(c, "big").Spec.Containers[0].Resources.Requests, DeepEquals, cpu("3"))
}

func (s *RebalancerSuite) TestGrowthFailureAfterShrinkIsReported(c *C) {
	// A pod which both shrinks and grows: memory shrinks and CPU grows. The shrink goes through
	// and the growth is refused.
	pod := managedPod("app", "1", "1")
	pod.Spec.Containers[0].Resources.Requests[corev1.ResourceMemory] = resource.MustParse("1Gi")
	proportional.SetOriginalResources(pod, proportional.RecordOriginalResources(pod))
	pod.Spec.Containers[0].Resources.Requests = corev1.ResourceList{
		corev1.ResourceCPU: resource.MustParse("1"), corev1.ResourceMemory: resource.MustParse("3Gi"),
	}
	node := testNode("node-1", "4")
	node.Status.Allocatable[corev1.ResourceMemory] = resource.MustParse("2Gi")
	p := testPolicy(func(spec *v1alpha1.ProportionalResourcePolicySpec) {
		spec.Resources = append(spec.Resources, v1alpha1.ResourcePoolSpec{Name: corev1.ResourceMemory, HeadroomPercent: new(int32)})
	})
	resizes := 0
	failSecond := interceptor.Funcs{SubResourcePatch: func(_ context.Context, _ client.Client, sub string, _ client.Object, _ client.Patch, _ ...client.SubResourcePatchOption) error {
		if sub != "resize" {
			return nil
		}
		resizes++
		if resizes == 2 {
			return errUnavailable
		}
		return nil
	}}
	f := newFixture(c, failSecond, p, node, pod)
	_, err := f.reconcile(c)
	c.Assert(err, IsNil)
	c.Check(resizes, Equals, 2)
	c.Check(f.pod(c, "app").Spec.Containers[0].Resources.Requests, DeepEquals, corev1.ResourceList{
		corev1.ResourceCPU: resource.MustParse("1"), corev1.ResourceMemory: resource.MustParse("2Gi"),
	}, Commentf("memory was shrunk, CPU wasn't grown"))
	c.Check(len(f.recorder.Events), Equals, 1)
}

func (s *RebalancerSuite) TestPodsDeletedDuringTheResizeAreSkipped(c *C) {
	gone := interceptor.Funcs{SubResourcePatch: func(_ context.Context, _ client.Client, sub string, obj client.Object, _ client.Patch, _ ...client.SubResourcePatchOption) error {
		if sub == "resize" {
			return apierrors.NewNotFound(schema.GroupResource{Resource: "pods"}, obj.GetName())
		}
		return nil
	}}
	f := newFixture(c, gone, testPolicy(nil), testNode("node-1", "4"), managedPod("app", "1", "1"))
	_, err := f.reconcile(c)
	c.Assert(err, IsNil)
	c.Check(len(f.recorder.Events), Equals, 0)
}

func (s *RebalancerSuite) TestSidecarsAreResizedAndOtherInitContainersAreNot(c *C) {
	pod := managedPod("app", "1", "1")
	pod.Spec.InitContainers = []corev1.Container{
		{Name: "setup", Resources: corev1.ResourceRequirements{Requests: cpu("1")}},
		{Name: "proxy", RestartPolicy: ptr.To(corev1.ContainerRestartPolicyAlways), Resources: corev1.ResourceRequirements{Requests: cpu("1")}},
	}
	pod.Spec.Containers[0].Resources.Requests = cpu("1")
	proportional.SetOriginalResources(pod, proportional.RecordOriginalResources(pod))
	f := newFixture(c, interceptor.Funcs{}, testPolicy(nil), testNode("node-1", "4"), pod)
	_, err := f.reconcile(c)
	c.Assert(err, IsNil)

	resized := f.pod(c, "app")
	// The pod's weight is its main container and sidecar (2 CPUs), so each doubles.
	c.Check(resized.Spec.Containers[0].Resources.Requests, DeepEquals, cpu("2"))
	c.Check(resized.Spec.InitContainers[1].Resources.Requests, DeepEquals, cpu("2"))
	c.Check(resized.Spec.InitContainers[0].Resources.Requests, DeepEquals, cpu("1"),
		Commentf("an init container which has finished can't be resized"))
}

func (s *RebalancerSuite) TestSidecarOutOfProportionAloneIsResized(c *C) {
	pod := managedPod("app", "1", "1")
	pod.Spec.InitContainers = []corev1.Container{
		{Name: "proxy", RestartPolicy: ptr.To(corev1.ContainerRestartPolicyAlways), Resources: corev1.ResourceRequirements{Requests: cpu("1")}},
	}
	proportional.SetOriginalResources(pod, proportional.RecordOriginalResources(pod))
	// Already in proportion apart from the sidecar.
	pod.Spec.Containers[0].Resources.Requests = cpu("2")
	f := newFixture(c, interceptor.Funcs{}, testPolicy(nil), testNode("node-1", "4"), pod)
	_, err := f.reconcile(c)
	c.Assert(err, IsNil)
	c.Check(f.pod(c, "app").Spec.InitContainers[0].Resources.Requests, DeepEquals, cpu("2"))
}

func (s *RebalancerSuite) TestLimitsRemovedSinceAdmissionAreRestored(c *C) {
	pod := managedPod("app", "1", "1")
	pod.Spec.Containers[0].Resources.Limits = cpu("2")
	proportional.SetOriginalResources(pod, proportional.RecordOriginalResources(pod))
	pod.Spec.Containers[0].Resources.Limits = nil
	f := newFixture(c, interceptor.Funcs{}, testPolicy(nil), testNode("node-1", "4"), pod)
	_, err := f.reconcile(c)
	c.Assert(err, IsNil)
	c.Check(f.pod(c, "app").Spec.Containers[0].Resources.Limits, DeepEquals, cpu("8"))
}

func (s *RebalancerSuite) TestPodLevelResourcesNeedNodeSupport(c *C) {
	podLevel := func(name, node string) *corev1.Pod {
		p := managedPod(name, "1", "1")
		p.Spec.NodeName = node
		p.Spec.Resources = &corev1.ResourceRequirements{Requests: cpu("1"), Limits: cpu("1")}
		proportional.SetOriginalResources(p, proportional.RecordOriginalResources(p))
		return p
	}
	f := newFixture(c, interceptor.Funcs{}, testPolicy(nil),
		testNode("node-1", "4", featurePodLevelResize), testNode("node-2", "4"),
		podLevel("supported", "node-1"), podLevel("unsupported", "node-2"), podLevel("unknown-node", "gone"),
		podLevel("unscheduled", ""))
	_, err := f.reconcile(c)
	c.Assert(err, IsNil)
	c.Check(f.resizes, HasLen, 2)
	c.Check(f.pod(c, "supported").Spec.Resources.Requests, DeepEquals, cpu("2"))
	c.Check(f.pod(c, "unscheduled").Spec.Resources.Requests, DeepEquals, cpu("2"),
		Commentf("a pod not yet bound to a node isn't checked against one"))
	c.Check(f.pod(c, "unsupported").Spec.Resources.Requests, DeepEquals, cpu("1"))
	c.Check(f.pod(c, "unknown-node").Spec.Resources.Requests, DeepEquals, cpu("1"))
}

func (s *RebalancerSuite) TestShrinkingPodLevelResourcesLowersThemFirst(c *C) {
	p := managedPod("app", "1", "1")
	p.Spec.Resources = &corev1.ResourceRequirements{Requests: cpu("1")}
	proportional.SetOriginalResources(p, proportional.RecordOriginalResources(p))
	p.Spec.Resources.Requests = cpu("8")
	f := newFixture(c, interceptor.Funcs{}, testPolicy(nil), testNode("node-1", "4", featurePodLevelResize), p)
	_, err := f.reconcile(c)
	c.Assert(err, IsNil)
	c.Check(f.resizes, DeepEquals, []string{"app=4/1", "app=4/4"},
		Commentf("the pod level shrinks to 4 before its container grows to 4"))
}

func (s *RebalancerSuite) TestAdoption(c *C) {
	adopting := testPolicy(func(spec *v1alpha1.ProportionalResourcePolicySpec) { spec.Rebalance.AdoptExistingPods = true })
	unmanaged := func(name string) *corev1.Pod {
		return &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Namespace: "team", Name: name},
			Spec: corev1.PodSpec{NodeName: "node-1", Containers: []corev1.Container{{
				Name: "main", Resources: corev1.ResourceRequirements{Requests: cpu("1")},
			}}},
		}
	}
	undecodable := unmanaged("undecodable")
	undecodable.Annotations = map[string]string{proportional.AnnotationOriginalResources: "{"}

	f := newFixture(c, interceptor.Funcs{}, adopting, testNode("node-1", "4"), unmanaged("existing"), undecodable)
	result, err := f.reconcile(c)
	c.Assert(err, IsNil)
	c.Check(result.RequeueAfter, Equals, time.Second, Commentf("rebalances again with the adopted pod"))
	_, err = proportional.OriginalResourcesOf(f.pod(c, "existing"))
	c.Check(err, IsNil)
	c.Check(f.pod(c, "undecodable").Annotations[proportional.AnnotationOriginalResources], Equals, "{",
		Commentf("an annotation which doesn't decode is left for a human to look at"))

	result, err = f.reconcile(c)
	c.Assert(err, IsNil)
	c.Check(result.RequeueAfter, Equals, resyncPeriod)
	c.Check(f.resizes, DeepEquals, []string{"existing=3"},
		Commentf("the pod which wasn't adopted is unmanaged, and its 1 CPU isn't shared out"))
}

func (s *RebalancerSuite) TestAdoptionErrors(c *C) {
	adopting := testPolicy(func(spec *v1alpha1.ProportionalResourcePolicySpec) { spec.Rebalance.AdoptExistingPods = true })
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: "team", Name: "existing"},
		Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "main", Resources: corev1.ResourceRequirements{Requests: cpu("1")}}}},
	}
	patchFails := func(err error) interceptor.Funcs {
		return interceptor.Funcs{Patch: func(context.Context, client.WithWatch, client.Object, client.Patch, ...client.PatchOption) error {
			return err
		}}
	}

	f := newFixture(c, patchFails(apierrors.NewNotFound(schema.GroupResource{Resource: "pods"}, "existing")), adopting, testNode("node-1", "4"), pod)
	result, err := f.reconcile(c)
	c.Check(err, IsNil, Commentf("a pod deleted before it was adopted is passed over"))
	c.Check(result.RequeueAfter, Equals, resyncPeriod)

	f = newFixture(c, patchFails(errUnavailable), adopting, testNode("node-1", "4"), pod)
	_, err = f.reconcile(c)
	c.Check(err, ErrorMatches, "adopting pod team/existing: .*")
}

func (s *RebalancerSuite) TestSetupNeedsThePolicyType(c *C) {
	scheme := runtime.NewScheme()
	c.Assert(clientgoscheme.AddToScheme(scheme), IsNil)
	mgr, err := ctrl.NewManager(&rest.Config{Host: "https://127.0.0.1:1"}, ctrl.Options{
		Scheme: scheme, Metrics: metricsserver.Options{BindAddress: "0"},
	})
	c.Assert(err, IsNil)
	r := &Rebalancer{Loader: &snapshot.Loader{PolicyName: "default"}}
	c.Check(r.SetupWithManager(mgr), ErrorMatches, "building rebalancer: .*")
	c.Check(r.Now, NotNil, Commentf("the clock defaults to the real one"))
}

func (s *RebalancerSuite) TestNodeChangesWhichTriggerARebalance(c *C) {
	base := testNode("node-1", "4")
	changes := map[string]func(*corev1.Node){
		"unschedulable":     func(n *corev1.Node) { n.Spec.Unschedulable = true },
		"taints":            func(n *corev1.Node) { n.Spec.Taints = []corev1.Taint{{Key: "k", Effect: corev1.TaintEffectNoSchedule}} },
		"labels":            func(n *corev1.Node) { n.Labels = map[string]string{"pool": "apps"} },
		"allocatable":       func(n *corev1.Node) { n.Status.Allocatable = cpu("8") },
		"declared features": func(n *corev1.Node) { n.Status.DeclaredFeatures = []string{featurePodLevelResize} },
		"deletion":          func(n *corev1.Node) { n.DeletionTimestamp = &metav1.Time{Time: now} },
	}
	predicate := nodeChanged()
	for name, change := range changes {
		updated := base.DeepCopy()
		change(updated)
		c.Check(predicate.Update(event.UpdateEvent{ObjectOld: base, ObjectNew: updated}), Equals, true, Commentf(name))
	}
	unrelated := base.DeepCopy()
	unrelated.Status.Conditions = []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}}
	c.Check(predicate.Update(event.UpdateEvent{ObjectOld: base, ObjectNew: unrelated}), Equals, false)
	c.Check(predicate.Update(event.UpdateEvent{ObjectOld: base, ObjectNew: &corev1.Pod{}}), Equals, true,
		Commentf("an object which isn't a node isn't filtered"))
}

func (s *RebalancerSuite) TestPodChangesWhichTriggerARebalance(c *C) {
	base := managedPod("app", "1", "1")
	changes := map[string]func(*corev1.Pod){
		"scheduled":      func(p *corev1.Pod) { p.Spec.NodeName = "node-2" },
		"finished":       func(p *corev1.Pod) { p.Status.Phase = corev1.PodSucceeded },
		"weights":        func(p *corev1.Pod) { p.Annotations[proportional.AnnotationOriginalResources] = "{}" },
		"excluded":       func(p *corev1.Pod) { p.Annotations[proportional.AnnotationExclude] = "true" },
		"containers":     func(p *corev1.Pod) { p.Spec.Containers[0].Resources.Requests = cpu("2") },
		"initContainers": func(p *corev1.Pod) { p.Spec.InitContainers = []corev1.Container{{Name: "setup"}} },
		"pod resources":  func(p *corev1.Pod) { p.Spec.Resources = &corev1.ResourceRequirements{Requests: cpu("1")} },
	}
	predicate := podChanged()
	for name, change := range changes {
		updated := base.DeepCopy()
		change(updated)
		c.Check(predicate.Update(event.UpdateEvent{ObjectOld: base, ObjectNew: updated}), Equals, true, Commentf(name))
	}
	unrelated := base.DeepCopy()
	unrelated.Status.PodIP = "10.0.0.1"
	c.Check(predicate.Update(event.UpdateEvent{ObjectOld: base, ObjectNew: unrelated}), Equals, false)
	c.Check(predicate.Update(event.UpdateEvent{ObjectOld: base, ObjectNew: &corev1.Node{}}), Equals, true,
		Commentf("an object which isn't a pod isn't filtered"))
}
