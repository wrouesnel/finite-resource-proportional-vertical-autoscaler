package webhook_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"testing"

	jsonpatch "github.com/evanphx/json-patch/v5"
	. "gopkg.in/check.v1"
	admissionv1 "k8s.io/api/admission/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	"github.com/wrouesnel/finite-resource-proportional-vertical-autoscaler/pkg/apis/v1alpha1"
	"github.com/wrouesnel/finite-resource-proportional-vertical-autoscaler/pkg/proportional"
	"github.com/wrouesnel/finite-resource-proportional-vertical-autoscaler/pkg/snapshot"
	"github.com/wrouesnel/finite-resource-proportional-vertical-autoscaler/pkg/webhook"
)

func Test(t *testing.T) { TestingT(t) }

type MutatorSuite struct{}

var _ = Suite(&MutatorSuite{})

var errUnavailable = errors.New("api server unavailable")

func newScheme(c *C) *runtime.Scheme {
	s := runtime.NewScheme()
	c.Assert(clientgoscheme.AddToScheme(s), IsNil)
	c.Assert(v1alpha1.AddToScheme(s), IsNil)
	return s
}

// mutator returns the webhook reading the given objects through a fake API server.
func mutator(c *C, funcs interceptor.Funcs, objs ...client.Object) *webhook.PodMutator {
	s := newScheme(c)
	reader := fake.NewClientBuilder().WithScheme(s).WithObjects(objs...).WithInterceptorFuncs(funcs).Build()
	return &webhook.PodMutator{
		Loader:  &snapshot.Loader{Reader: reader, PolicyName: "default", Entries: proportional.NewEntryCache()},
		Decoder: admission.NewDecoder(s),
	}
}

func policy(mutate func(*v1alpha1.ProportionalResourcePolicySpec)) *v1alpha1.ProportionalResourcePolicy {
	p := &v1alpha1.ProportionalResourcePolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "default"},
		Spec: v1alpha1.ProportionalResourcePolicySpec{
			Resources: []v1alpha1.ResourcePoolSpec{{Name: corev1.ResourceCPU, HeadroomPercent: new(int32)}},
		},
	}
	if mutate != nil {
		mutate(&p.Spec)
	}
	return p
}

// node is a node with cpu allocatable CPUs.
func node(cpu string) *corev1.Node {
	return &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: "node-" + cpu},
		Status:     corev1.NodeStatus{Allocatable: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse(cpu)}},
	}
}

func appPod(containers ...corev1.Container) *corev1.Pod {
	return &corev1.Pod{
		TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "Pod"},
		ObjectMeta: metav1.ObjectMeta{GenerateName: "app-"},
		Spec:       corev1.PodSpec{Containers: containers},
	}
}

func container(name, cpu string) corev1.Container {
	return corev1.Container{Name: name, Resources: corev1.ResourceRequirements{
		Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse(cpu)},
	}}
}

func createRequest(c *C, pod *corev1.Pod) admission.Request {
	raw, err := json.Marshal(pod)
	c.Assert(err, IsNil)
	return admission.Request{AdmissionRequest: admissionv1.AdmissionRequest{
		UID:       "request",
		Operation: admissionv1.Create,
		Namespace: "team",
		Object:    runtime.RawExtension{Raw: raw},
	}}
}

// patched applies the response's patch to the pod of the request.
func patched(c *C, req admission.Request, resp admission.Response) *corev1.Pod {
	c.Assert(resp.Allowed, Equals, true, Commentf("%v", resp.Result))
	ops, err := json.Marshal(resp.Patches)
	c.Assert(err, IsNil)
	patch, err := jsonpatch.DecodePatch(ops)
	c.Assert(err, IsNil)
	raw, err := patch.Apply(req.Object.Raw)
	c.Assert(err, IsNil)
	out := &corev1.Pod{}
	c.Assert(json.Unmarshal(raw, out), IsNil)
	return out
}

func recordedCPU(orig *proportional.OriginalResources, name string) string {
	q := orig.Containers[name].Requests[corev1.ResourceCPU]
	return q.String()
}

func cpuOf(c corev1.Container) string {
	q := c.Resources.Requests[corev1.ResourceCPU]
	return q.String()
}

func (s *MutatorSuite) TestOnlyPodCreationIsHandled(c *C) {
	m := mutator(c, interceptor.Funcs{})
	req := createRequest(c, appPod(container("main", "1")))
	req.Operation = admissionv1.Update
	resp := m.Handle(context.Background(), req)
	c.Check(resp.Allowed, Equals, true)
	c.Check(resp.Patches, HasLen, 0)

	req = createRequest(c, appPod(container("main", "1")))
	req.SubResource = "ephemeralcontainers"
	resp = m.Handle(context.Background(), req)
	c.Check(resp.Allowed, Equals, true)
	c.Check(resp.Patches, HasLen, 0)
}

func (s *MutatorSuite) TestUndecodablePodIsRejected(c *C) {
	req := createRequest(c, appPod())
	req.Object.Raw = []byte("{not json")
	resp := mutator(c, interceptor.Funcs{}).Handle(context.Background(), req)
	c.Check(resp.Allowed, Equals, false)
	c.Check(resp.Result.Code, Equals, int32(http.StatusBadRequest))
}

func (s *MutatorSuite) TestPodsAreLeftAloneWithoutAnActivePolicy(c *C) {
	invalid := policy(func(spec *v1alpha1.ProportionalResourcePolicySpec) { spec.ExcludedNamespaces = []string{"["} })
	suspended := policy(func(spec *v1alpha1.ProportionalResourcePolicySpec) { spec.Suspend = true })
	for _, tc := range []struct {
		name   string
		policy client.Object
	}{
		{"no policy", nil},
		{"policy is suspended", suspended},
		{"policy is invalid", invalid},
	} {
		objs := []client.Object{node("4")}
		if tc.policy != nil {
			objs = append(objs, tc.policy)
		}
		resp := mutator(c, interceptor.Funcs{}, objs...).Handle(context.Background(), createRequest(c, appPod(container("main", "1"))))
		c.Check(resp.Allowed, Equals, true, Commentf(tc.name))
		c.Check(resp.Patches, HasLen, 0, Commentf(tc.name))
		c.Check(resp.Result.Message, Equals, tc.name)
	}
}

func (s *MutatorSuite) TestExcludedPodsAreLeftAlone(c *C) {
	pod := appPod(container("main", "1"))
	pod.Annotations = map[string]string{proportional.AnnotationExclude: "true"}
	resp := mutator(c, interceptor.Funcs{}, policy(nil), node("4")).Handle(context.Background(), createRequest(c, pod))
	c.Check(resp.Allowed, Equals, true)
	c.Check(resp.Patches, HasLen, 0)
}

func (s *MutatorSuite) TestReadErrorsRejectThePod(c *C) {
	failGet := interceptor.Funcs{Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
		return errUnavailable
	}}
	failList := interceptor.Funcs{List: func(context.Context, client.WithWatch, client.ObjectList, ...client.ListOption) error {
		return errUnavailable
	}}
	for _, funcs := range []interceptor.Funcs{failGet, failList} {
		resp := mutator(c, funcs, policy(nil), node("4")).Handle(context.Background(), createRequest(c, appPod(container("main", "1"))))
		c.Check(resp.Allowed, Equals, false)
		c.Check(resp.Result.Code, Equals, int32(http.StatusInternalServerError))
	}
}

func (s *MutatorSuite) TestNewPodIsScaledAndRecorded(c *C) {
	req := createRequest(c, appPod(container("main", "1")))
	pod := patched(c, req, mutator(c, interceptor.Funcs{}, policy(nil), node("4")).Handle(context.Background(), req))

	c.Check(cpuOf(pod.Spec.Containers[0]), Equals, "4", Commentf("the only managed pod gets the whole cluster"))
	c.Check(pod.Namespace, Equals, "", Commentf("the namespace isn't patched into the pod"))
	orig, err := proportional.OriginalResourcesOf(pod)
	c.Assert(err, IsNil)
	c.Check(recordedCPU(orig, "main"), Equals, "1")
}

func (s *MutatorSuite) TestReinvocationKeepsRecordedWeightsAndRecordsNewContainers(c *C) {
	// The pod was scaled from 1 CPU to 4 on first admission, then another webhook injected a sidecar.
	pod := appPod(container("main", "4"))
	proportional.SetOriginalResources(pod, proportional.RecordOriginalResources(appPod(container("main", "1"))))
	pod.Spec.Containers = append(pod.Spec.Containers, container("injected", "1"))

	req := createRequest(c, pod)
	out := patched(c, req, mutator(c, interceptor.Funcs{}, policy(nil), node("4")).Handle(context.Background(), req))

	c.Check(cpuOf(out.Spec.Containers[0]), Equals, "2", Commentf("weighed by its recorded 1 CPU, not its scaled 4"))
	c.Check(cpuOf(out.Spec.Containers[1]), Equals, "2")
	orig, err := proportional.OriginalResourcesOf(out)
	c.Assert(err, IsNil)
	c.Check(recordedCPU(orig, "main"), Equals, "1")
	c.Check(recordedCPU(orig, "injected"), Equals, "1")
}
