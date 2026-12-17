package v1alpha1_test

import (
	"math/rand"
	"reflect"
	"testing"
	"time"

	. "gopkg.in/check.v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/apitesting/fuzzer"
	"k8s.io/apimachinery/pkg/api/equality"
	metafuzzer "k8s.io/apimachinery/pkg/apis/meta/fuzzer"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/serializer"
	"k8s.io/utils/ptr"

	"github.com/wrouesnel/finite-resource-proportional-vertical-autoscaler/pkg/apis/v1alpha1"
)

func Test(t *testing.T) { TestingT(t) }

type DefaultsSuite struct{}

var _ = Suite(&DefaultsSuite{})

func (s *DefaultsSuite) TestUnsetFieldsTakeTheCRDDefaults(c *C) {
	pool := &v1alpha1.ResourcePoolSpec{}
	c.Check(pool.HeadroomPercentOrDefault(), Equals, v1alpha1.DefaultHeadroomPercent)

	spec := &v1alpha1.ProportionalResourcePolicySpec{}
	c.Check(spec.SubtractUnmanagedOrDefault(), Equals, true)
	c.Check(spec.LimitPolicyOrDefault(), Equals, v1alpha1.LimitPolicyProportional)
	c.Check(spec.Rebalance.ModeOrDefault(), Equals, v1alpha1.RebalanceModeInPlace)
	c.Check(spec.Rebalance.TolerancePercentOrDefault(), Equals, v1alpha1.DefaultTolerancePercent)
	c.Check(spec.Rebalance.MinIntervalOrDefault(), Equals, v1alpha1.DefaultMinInterval)

	names := []corev1.ResourceName{}
	for _, pool := range spec.ResourcePools() {
		c.Check(pool.Capacity, IsNil)
		c.Check(pool.HeadroomPercentOrDefault(), Equals, v1alpha1.DefaultHeadroomPercent)
		names = append(names, pool.Name)
	}
	c.Check(names, DeepEquals, v1alpha1.DefaultResources)
}

func (s *DefaultsSuite) TestSetFieldsAreKept(c *C) {
	pool := &v1alpha1.ResourcePoolSpec{Name: corev1.ResourceCPU, HeadroomPercent: ptr.To[int32](0)}
	c.Check(pool.HeadroomPercentOrDefault(), Equals, int32(0))

	spec := &v1alpha1.ProportionalResourcePolicySpec{
		Resources:         []v1alpha1.ResourcePoolSpec{*pool},
		SubtractUnmanaged: ptr.To(false),
		LimitPolicy:       v1alpha1.LimitPolicyUnchanged,
		Rebalance: v1alpha1.RebalanceSpec{
			Mode:             v1alpha1.RebalanceModeDisabled,
			TolerancePercent: ptr.To[int32](0),
			MinInterval:      &metav1.Duration{Duration: time.Hour},
		},
	}
	c.Check(spec.ResourcePools(), DeepEquals, []v1alpha1.ResourcePoolSpec{*pool})
	c.Check(spec.SubtractUnmanagedOrDefault(), Equals, false)
	c.Check(spec.LimitPolicyOrDefault(), Equals, v1alpha1.LimitPolicyUnchanged)
	c.Check(spec.Rebalance.ModeOrDefault(), Equals, v1alpha1.RebalanceModeDisabled)
	c.Check(spec.Rebalance.TolerancePercentOrDefault(), Equals, int32(0))
	c.Check(spec.Rebalance.MinIntervalOrDefault(), Equals, time.Hour)
}

type DeepCopySuite struct{}

var _ = Suite(&DeepCopySuite{})

// deepCopier is a generated type: DeepCopyInto is checked through DeepCopy, which calls it.
type deepCopier[T any] interface {
	*T
	DeepCopy() *T
}

// checkDeepCopies fills objects of type T with random values, some fields left nil, and checks
// that each deep copy is equal to its original and shares no memory with it.
func checkDeepCopies[T any, PT deepCopier[T]](c *C) {
	scheme := runtime.NewScheme()
	c.Assert(v1alpha1.AddToScheme(scheme), IsNil)
	filler := fuzzer.FuzzerFor(metafuzzer.Funcs, rand.NewSource(1), serializer.NewCodecFactory(scheme))
	for range 200 {
		original := PT(new(T))
		filler.Fill(original)
		copied := original.DeepCopy()
		c.Assert(equality.Semantic.DeepEqual(original, copied), Equals, true)
		checkNoSharedMemory(c, reflect.ValueOf(original).Elem(), reflect.ValueOf(copied).Elem(), reflect.TypeFor[T]().String())
	}
	c.Check(PT(nil).DeepCopy(), IsNil)
}

// checkNoSharedMemory fails if any pointer, slice or map reachable from a is also reachable at the
// same place in b. Time locations are immutable, and copies of a time share them.
func checkNoSharedMemory(c *C, a, b reflect.Value, path string) {
	if a.Type() == reflect.TypeFor[*time.Location]() {
		return
	}
	switch a.Kind() {
	case reflect.Pointer:
		if a.IsNil() {
			return
		}
		c.Assert(a.Pointer(), Not(Equals), b.Pointer(), Commentf("%s is shared", path))
		checkNoSharedMemory(c, a.Elem(), b.Elem(), path)
	case reflect.Slice:
		if a.Len() == 0 {
			return
		}
		c.Assert(a.Pointer(), Not(Equals), b.Pointer(), Commentf("%s is shared", path))
		for i := range a.Len() {
			checkNoSharedMemory(c, a.Index(i), b.Index(i), path+"[]")
		}
	case reflect.Map:
		if a.Len() == 0 {
			return
		}
		c.Assert(a.Pointer(), Not(Equals), b.Pointer(), Commentf("%s is shared", path))
		for _, key := range a.MapKeys() {
			checkNoSharedMemory(c, a.MapIndex(key), b.MapIndex(key), path+"[key]")
		}
	case reflect.Struct:
		for i := range a.NumField() {
			checkNoSharedMemory(c, a.Field(i), b.Field(i), path+"."+a.Type().Field(i).Name)
		}
	default:
	}
}

func (s *DeepCopySuite) TestPolicy(c *C) {
	checkDeepCopies[v1alpha1.ProportionalResourcePolicy](c)
}

func (s *DeepCopySuite) TestPolicyList(c *C) {
	checkDeepCopies[v1alpha1.ProportionalResourcePolicyList](c)
}

func (s *DeepCopySuite) TestSpecAndStatusTypes(c *C) {
	checkDeepCopies[v1alpha1.ProportionalResourcePolicySpec](c)
	checkDeepCopies[v1alpha1.ProportionalResourcePolicyStatus](c)
	checkDeepCopies[v1alpha1.ResourcePoolSpec](c)
	checkDeepCopies[v1alpha1.ResourcePoolStatus](c)
	checkDeepCopies[v1alpha1.RebalanceSpec](c)
}

func (s *DeepCopySuite) TestObjectsCopyAsRuntimeObjects(c *C) {
	policy := &v1alpha1.ProportionalResourcePolicy{ObjectMeta: metav1.ObjectMeta{Name: "default"}}
	c.Check(policy.DeepCopyObject(), DeepEquals, runtime.Object(policy.DeepCopy()))
	list := &v1alpha1.ProportionalResourcePolicyList{Items: []v1alpha1.ProportionalResourcePolicy{*policy}}
	c.Check(list.DeepCopyObject(), DeepEquals, runtime.Object(list.DeepCopy()))

	c.Check((*v1alpha1.ProportionalResourcePolicy)(nil).DeepCopyObject(), IsNil)
	c.Check((*v1alpha1.ProportionalResourcePolicyList)(nil).DeepCopyObject(), IsNil)
}

func (s *DeepCopySuite) TestStatusRebalanceTime(c *C) {
	status := &v1alpha1.ProportionalResourcePolicyStatus{LastRebalanceTime: &metav1.Time{Time: time.Unix(1000, 0)}}
	copied := status.DeepCopy()
	c.Check(copied, DeepEquals, status)
	c.Check(copied.LastRebalanceTime, Not(Equals), status.LastRebalanceTime)
}
