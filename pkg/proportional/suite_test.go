package proportional_test

import (
	"math"
	"math/big"
	"testing"

	. "gopkg.in/check.v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/wrouesnel/finite-resource-proportional-vertical-autoscaler/pkg/apis/v1alpha1"
	"github.com/wrouesnel/finite-resource-proportional-vertical-autoscaler/pkg/proportional"
)

func Test(t *testing.T) { TestingT(t) }

type ProportionalSuite struct{}

var _ = Suite(&ProportionalSuite{})

func (s *ProportionalSuite) TestRecordMissingAddsOnlyNewContainers(c *C) {
	p := pod("team", "app", resources("100m", "100Mi"), nil)
	orig := proportional.RecordOriginalResources(p)

	// The pod was scaled down, then another webhook injected a sidecar and an init container.
	p.Spec.Containers[0].Resources.Requests = resources("10m", "10Mi")
	p.Spec.Containers = append(p.Spec.Containers, corev1.Container{
		Name: "injected", Resources: corev1.ResourceRequirements{Requests: resources("50m", "")},
	})
	p.Spec.InitContainers = []corev1.Container{{
		Name: "setup", Resources: corev1.ResourceRequirements{Requests: resources("", "20Mi")},
	}}
	orig.InitContainers = nil
	orig.RecordMissing(p)

	c.Check(orig.Containers["main"].Requests, DeepEquals, resources("100m", "100Mi"),
		Commentf("the recorded original of an existing container is kept"))
	c.Check(orig.Containers["injected"].Requests, DeepEquals, resources("50m", ""))
	c.Check(orig.InitContainers["setup"].Requests, DeepEquals, resources("", "20Mi"))
}

func (s *ProportionalSuite) TestInvalidNodeSelectorIsRejected(c *C) {
	spec := cpuMemSpec()
	spec.NodeSelector = &metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{{
		Key: "zone", Operator: "Near", Values: []string{"a"},
	}}}
	_, err := proportional.NewClassifier(spec, "")
	c.Check(err, ErrorMatches, "invalid node selector: .*")
}

func (s *ProportionalSuite) TestNodeSelectorLimitsCountedNodes(c *C) {
	spec := cpuMemSpec()
	spec.NodeSelector = &metav1.LabelSelector{MatchLabels: map[string]string{"pool": "apps"}}
	classifier, err := proportional.NewClassifier(spec, "")
	c.Assert(err, IsNil)

	apps := node("apps", "4", "4Gi")
	apps.Labels = map[string]string{"pool": "apps"}
	system := node("system", "4", "4Gi")
	system.Labels = map[string]string{"pool": "system"}
	c.Check(classifier.NodeCounted(&apps), Equals, true)
	c.Check(classifier.NodeCounted(&system), Equals, false)

	plan := proportional.BuildPlan(classifier, spec, []corev1.Node{apps, system}, nil)
	c.Check(plan.CountedNodes, Equals, 1)
}

func (s *ProportionalSuite) TestMirrorPodsAreNotEligible(c *C) {
	classifier, err := proportional.NewClassifier(cpuMemSpec(), "")
	c.Assert(err, IsNil)
	p := pod("team", "static", resources("100m", ""), nil)
	c.Check(classifier.Eligible(p), Equals, true)
	p.Annotations = map[string]string{corev1.MirrorPodAnnotationKey: "hash"}
	c.Check(classifier.Eligible(p), Equals, false)
}

func (s *ProportionalSuite) TestOverheadOfManagedPodsIsReserved(c *C) {
	spec := cpuMemSpec()
	spec.Resources = []v1alpha1.ResourcePoolSpec{{Name: corev1.ResourceCPU, HeadroomPercent: new(int32)}}
	classifier, err := proportional.NewClassifier(spec, "")
	c.Assert(err, IsNil)

	withOverhead := pod("team", "kata", resources("1", ""), nil)
	withOverhead.Spec.Overhead = resources("250m", "")
	proportional.SetOriginalResources(withOverhead, proportional.RecordOriginalResources(withOverhead))
	entries := proportional.NewEntryCache().Entries(classifier, []corev1.Pod{*withOverhead})

	plan := proportional.BuildPlan(classifier, spec, []corev1.Node{node("n", "4", "")}, entries)
	c.Assert(plan.Pools, HasLen, 1)
	c.Check(plan.Pools[0].Overhead, Equals, int64(250))
	c.Check(plan.Pools[0].Available, Equals, int64(3750),
		Commentf("the overhead is not shared out, since the pod holds it whatever its requests"))
}

func (s *ProportionalSuite) TestScaleUnitsKeepsValuesWhichWouldOverflow(c *C) {
	c.Check(proportional.ScaleUnits(corev1.ResourceCPU, math.MaxInt64, big.NewRat(4, 1)), Equals, int64(math.MaxInt64))
}

func (s *ProportionalSuite) TestContainersWithoutRecordedResourcesAreNotScaled(c *C) {
	p := pod("team", "app", resources("100m", ""), nil)
	orig := proportional.RecordOriginalResources(p)
	unrecorded := corev1.Container{Name: "unrecorded", Resources: corev1.ResourceRequirements{Requests: resources("300m", "")}}
	p.Spec.Containers = append(p.Spec.Containers, unrecorded)

	scaled := proportional.ScalePod(p, orig, &proportional.ScaleOptions{
		Factors: map[corev1.ResourceName]*big.Rat{corev1.ResourceCPU: big.NewRat(2, 1)},
	})
	scaledCPU := scaled.Spec.Containers[0].Resources.Requests[corev1.ResourceCPU]
	c.Check(scaledCPU.String(), Equals, "200m")
	c.Check(scaled.Spec.Containers[1].Resources, DeepEquals, unrecorded.Resources)
}
