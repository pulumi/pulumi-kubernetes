package test

import (
	"testing"

	"github.com/pulumi/providertest/pulumitest"
	"github.com/pulumi/providertest/pulumitest/opttest"
	"github.com/pulumi/pulumi/sdk/v3/go/auto/optup"
	"github.com/stretchr/testify/assert"
)

// TestChartV4 deploys a complex stack using chart/v4 package.
func TestChartv4(t *testing.T) {
	test := pulumitest.NewPulumiTest(t, "testdata/chartv4", opttest.SkipInstall())
	t.Logf("into %s", test.WorkingDir())
	t.Cleanup(func() {
		test.Destroy(t)
	})
	test.Preview(t)
	up := test.Up(t)
	assert.Regexp(t, `^\d+\.\d+\.\d+\.\d+$`, up.Outputs["webhookClusterIP"].Value,
		"resourceMap should resolve the webhook Service to a live resource with a cluster IP")
	test.Up(t, optup.ExpectNoChanges())
}
