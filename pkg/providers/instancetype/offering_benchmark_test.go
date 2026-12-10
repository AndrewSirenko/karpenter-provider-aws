/*
Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package instancetype_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"testing"

	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/awslabs/operatorpkg/status"
	"github.com/samber/lo"
	"sigs.k8s.io/karpenter/pkg/test/v1alpha1"

	corecloudprovider "sigs.k8s.io/karpenter/pkg/cloudprovider"
	coreoptions "sigs.k8s.io/karpenter/pkg/operator/options"
	coretest "sigs.k8s.io/karpenter/pkg/test"

	"github.com/aws/karpenter-provider-aws/pkg/apis"
	v1 "github.com/aws/karpenter-provider-aws/pkg/apis/v1"
	"github.com/aws/karpenter-provider-aws/pkg/operator/options"
	"github.com/aws/karpenter-provider-aws/pkg/test"
)

// BenchmarkList builds every instance type and offering for one NodeClass from scratch.
// Set INSTANCE_TYPE_FIXTURE_DIR to a directory holding the JSON output of
// `aws ec2 describe-instance-types`, `describe-instance-type-offerings --location-type availability-zone`
// and `describe-availability-zones` (instance-types.json, offerings.json, azs.json) to run against a real region.
func BenchmarkList(b *testing.B) {
	bctx := coreoptions.ToContext(context.Background(), coretest.Options(coretest.OptionsFields{FeatureGates: coretest.FeatureGates{ReservedCapacity: lo.ToPtr(true)}}))
	bctx = options.ToContext(bctx, test.Options())
	benv := coretest.NewEnvironment(coretest.WithCRDs(apis.CRDs...), coretest.WithCRDs(v1alpha1.CRDs...))
	defer func() { _ = benv.Stop() }()
	aenv := test.NewEnvironment(bctx, benv)

	subnets := []v1.Subnet{{ID: "subnet-test1", Zone: "test-zone-1a", ZoneID: "tstz1-1a"}, {ID: "subnet-test2", Zone: "test-zone-1b", ZoneID: "tstz1-1b"}, {ID: "subnet-test3", Zone: "test-zone-1c", ZoneID: "tstz1-1c"}}
	if dir := os.Getenv("INSTANCE_TYPE_FIXTURE_DIR"); dir != "" {
		subnets = loadFixture(b, aenv, dir)
	}
	nodeClass := test.EC2NodeClass(v1.EC2NodeClass{Status: v1.EC2NodeClassStatus{
		InstanceProfile: "test-profile",
		SecurityGroups:  []v1.SecurityGroup{{ID: "sg-test1"}},
		Subnets:         subnets,
	}})
	nodeClass.StatusConditions().SetTrue(status.ConditionReady)
	if err := aenv.InstanceTypesProvider.UpdateInstanceTypes(bctx); err != nil {
		b.Fatal(err)
	}
	if err := aenv.InstanceTypesProvider.UpdateInstanceTypeOfferings(bctx); err != nil {
		b.Fatal(err)
	}
	list := func() int {
		aenv.InstanceTypeCache.Flush()
		aenv.OfferingCache.Flush()
		its, err := aenv.InstanceTypesProvider.List(bctx, nodeClass)
		if err != nil {
			b.Fatal(err)
		}
		return lo.SumBy(its, func(it *corecloudprovider.InstanceType) int { return len(it.Offerings) })
	}

	b.ReportAllocs()
	for b.Loop() {
		list()
	}
	b.StopTimer()

	aenv.InstanceTypeCache.Flush()
	aenv.OfferingCache.Flush()
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	offerings := list()
	runtime.GC()
	runtime.ReadMemStats(&after)
	b.ReportMetric(float64(after.HeapAlloc-before.HeapAlloc)/(1<<20), "retained-MiB")
	b.ReportMetric(float64(offerings), "offerings")
}

func loadFixture(b *testing.B, aenv *test.Environment, dir string) []v1.Subnet {
	read := func(name string, out any) {
		data, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			b.Fatal(err)
		}
		if err := json.Unmarshal(data, out); err != nil {
			b.Fatal(err)
		}
	}
	its := &ec2.DescribeInstanceTypesOutput{}
	read("instance-types.json", its)
	// Match the filters UpdateInstanceTypes sends to EC2, which the fake ignores
	its.InstanceTypes = lo.Filter(its.InstanceTypes, func(info ec2types.InstanceTypeInfo, _ int) bool {
		return slices.Contains(info.SupportedVirtualizationTypes, ec2types.VirtualizationTypeHvm) &&
			lo.ContainsBy(info.ProcessorInfo.SupportedArchitectures, func(a ec2types.ArchitectureType) bool {
				return a == ec2types.ArchitectureTypeX8664 || a == ec2types.ArchitectureTypeArm64
			})
	})
	offerings := &ec2.DescribeInstanceTypeOfferingsOutput{}
	read("offerings.json", offerings)
	azs := &ec2.DescribeAvailabilityZonesOutput{}
	read("azs.json", azs)
	aenv.EC2API.DescribeInstanceTypesOutput.Set(its)
	aenv.EC2API.DescribeInstanceTypeOfferingsOutput.Set(offerings)
	aenv.EC2API.DescribeAvailabilityZonesOutput.Set(azs)
	return lo.Map(azs.AvailabilityZones, func(az ec2types.AvailabilityZone, i int) v1.Subnet {
		return v1.Subnet{ID: "subnet-" + *az.ZoneId, Zone: *az.ZoneName, ZoneID: *az.ZoneId}
	})
}
