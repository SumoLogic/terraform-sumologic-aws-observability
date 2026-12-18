package source_test

import (
	"strings"
	"testing"
	"time"

	"github.com/SumoLogic/terraform-sumologic-aws-observability/test/testresources"
	"github.com/gruntwork-io/terratest/modules/terraform"
	test_structure "github.com/gruntwork-io/terratest/modules/test-structure"
	tfjson "github.com/hashicorp/terraform-json"
	"github.com/stretchr/testify/assert"
)

// Host Metrics field tests for add_fields_to_host_metrics_sources.
//
// The option adds the account, accountid and Namespace fields to the EXISTING Host Metrics
// sources of the EC2 instances in the account/region. It never creates a source.
//
//   - TestHostMetrics_DisabledByDefault / _EnabledPlan only run `terraform plan`. They create
//     nothing and need only Sumo + AWS credentials.
//   - TestHostMetrics_AddAndRemoveFields is the real end-to-end test. It launches an EC2 instance
//     with a Sumo Installed Collector and a Host Metrics source, so it needs an installation token
//     in SUMO_INSTALL_TOKEN and is skipped without one.

// hostMetricsWaitDelays is how long each wait phase polls for Host Metrics (about 5.5 minutes).
// Data normally arrives within a minute of the source starting. A source that starts before the
// collector has loaded its EC2 metadata never gets the InstanceId tag, so waiting longer for it
// would not help; the helper delays creating the source instead (see SumoHostMetricsInstance.Create).
var hostMetricsWaitDelays = []time.Duration{
	30 * time.Second,
	time.Minute,
	time.Minute,
	time.Minute,
	2 * time.Minute,
}

const (
	hostMetricsResource = `module.collection-module.null_resource.AddFieldsToHostMetricsSources["add_fields_to_source"]`
	hostMetricsData     = `module.collection-module.data.aws_instances.host_metrics["host_metrics"]`
)

// hostMetricsFieldsOnly turns off every other source so only the Host Metrics feature is exercised.
//
// With every source off the module creates neither a collector nor an IAM role (it only
// creates them when at least one source is enabled), so the example's outputs that read them
// fail with "Unsupported attribute". The Host Metrics feature needs neither, so:
//   - create_collector is false, which makes the "sumologic_collector" output evaluate to "".
//   - executeTest2 is the example's own switch for this "nothing collected" case; it skips the
//     "aws_iam_role" output.
func hostMetricsFieldsOnly(enabled bool) map[string]interface{} {
	return map[string]interface{}{
		"collect_elb":                        false,
		"collect_classic_lb":                 false,
		"collect_cloudtrail":                 false,
		"collect_logs_cloudwatch":            "None",
		"collect_metric_cloudwatch":          "None",
		"create_collector":                   false,
		"executeTest2":                       true,
		"add_fields_to_host_metrics_sources": enabled,
	}
}

// planHostMetrics runs init + plan for the testSource example and returns the parsed plan.
// Like the other source tests, the required variables (Sumo credentials, org ID, environment,
// account alias) come from the example's main.auto.tfvars.
// terratest's NoLog variant is used because the plan JSON contains the Sumo access key.
func planHostMetrics(t *testing.T, vars map[string]interface{}) *terraform.PlanStruct {
	t.Helper()
	requireSumoCreds(t)

	opts := terraform.WithDefaultRetryableErrors(t, &terraform.Options{
		TerraformDir: testSourceDir,
		Vars:         vars,
		NoColor:      true,
	})
	return terraform.InitAndPlanAndShowWithStructNoLogTempPlanFile(t, opts)
}

// planHasDataSource reports whether the plan contains the data source at the given address.
// Data sources that Terraform can already read while planning are stored in the plan's
// prior state (not in planned_values, which only lists resources that will be managed).
func planHasDataSource(plan *terraform.PlanStruct, address string) bool {
	if _, ok := plan.ResourcePlannedValuesMap[address]; ok {
		return true
	}
	if plan.RawPlan.PriorState == nil || plan.RawPlan.PriorState.Values == nil {
		return false
	}
	return stateModuleHas(plan.RawPlan.PriorState.Values.RootModule, address)
}

func stateModuleHas(m *tfjson.StateModule, address string) bool {
	if m == nil {
		return false
	}
	for _, r := range m.Resources {
		if r.Address == address {
			return true
		}
	}
	for _, c := range m.ChildModules {
		if stateModuleHas(c, address) {
			return true
		}
	}
	return false
}

func requireSumoCreds(t *testing.T) {
	t.Helper()
	for _, k := range []string{"sumologic_access_id", "sumologic_access_key", "sumologic_organization_id", "sumologic_environment", "aws_account_alias"} {
		if getProperty(k) == "" {
			t.Skipf("%q is not set in examples/sourcemodule/testSource/main.auto.tfvars", k)
		}
	}
}

// TestHostMetrics_DisabledByDefault verifies the feature is opt-in: with the option left
// off, nothing for Host Metrics is planned and no EC2 lookup is made.
func TestHostMetrics_DisabledByDefault(t *testing.T) {
	// Not parallel: the plan tests run `terraform init` in the shared testSource directory, and two
	// concurrent inits corrupt .terraform/modules/modules.json ("Failed to read module manifest").

	// The option is not passed at all, so the example's default applies.
	vars := hostMetricsFieldsOnly(false)
	delete(vars, "add_fields_to_host_metrics_sources")

	plan := planHostMetrics(t, vars)

	_, found := plan.ResourcePlannedValuesMap[hostMetricsResource]
	assert.False(t, found, "[hostmetrics] resource must not be planned when the option is not set")
	assert.False(t, planHasDataSource(plan, hostMetricsData),
		"[hostmetrics] aws_instances lookup must not run when the option is not set")

	for addr := range plan.ResourcePlannedValuesMap {
		assert.NotContains(t, addr, "AddFieldsToHostMetricsSources", "[hostmetrics] unexpected resource: %s", addr)
	}
}

// TestHostMetrics_EnabledPlan verifies that enabling the option plans the Host Metrics resource
// with the same fields as the host_metrics_add_fields CloudFormation template.
func TestHostMetrics_EnabledPlan(t *testing.T) {
	// Not parallel, for the same reason as TestHostMetrics_DisabledByDefault.

	plan := planHostMetrics(t, hostMetricsFieldsOnly(true))

	res, found := plan.ResourcePlannedValuesMap[hostMetricsResource]
	if !assert.True(t, found, "[hostmetrics] %s must be planned when the option is on", hostMetricsResource) {
		return
	}
	assert.True(t, planHasDataSource(plan, hostMetricsData),
		"[hostmetrics] aws_instances lookup must run when the option is on")

	triggers, _ := res.AttributeValues["triggers"].(map[string]interface{})
	fields, _ := triggers["fields"].(string)
	assert.Contains(t, fields, `"Namespace":"AWS/EC2"`, "[hostmetrics] Namespace field")
	assert.Contains(t, fields, `"account":`, "[hostmetrics] account field")
	assert.Contains(t, fields, `"accountid":`, "[hostmetrics] accountid field")
	assert.True(t, strings.HasSuffix(triggers["script"].(string), "attach_fields_to_source.py"),
		"[hostmetrics] must reuse attach_fields_to_source.py, got %v", triggers["script"])

	// The feature must not create any Sumo Logic source of its own.
	for addr := range plan.ResourcePlannedValuesMap {
		assert.NotContains(t, addr, "sumologic_polling_source", "[hostmetrics] no source may be created: %s", addr)
	}
}

// TestHostMetrics_AddAndRemoveFields is the end-to-end test against a real Host Metrics source.
//
//  1. launches an EC2 instance that installs a Sumo Installed Collector, then adds a Host Metrics source
//  2. waits until its metrics are queryable (the module only finds sources active in the last hour)
//  3. apply: the three fields appear on the source
//  4. a field added by hand survives destroy, while the three managed fields are removed
func TestHostMetrics_AddAndRemoveFields(t *testing.T) {
	t.Parallel()
	workingDir := testSourceDir

	token := testresources.HostMetricsInstallToken()
	if token == "" {
		t.Skipf("%s not set: create an Installation Token in Sumo Logic and export it to run this test",
			testresources.HostMetricsInstallTokenEnv)
	}
	requireSumoCreds(t)
	// The helpers call the Sumo API directly. Fail fast if no base URL could be derived, instead
	// of launching EC2 and waiting 10 minutes for a collector the test can never see.
	if getSumologicURL() == "" {
		t.Skip(`could not work out the Sumo Logic API URL: set "sumologic_environment" in examples/sourcemodule/testSource/main.auto.tfvars`)
	}

	// The test runs for 10+ minutes and uses AWS at the start (launch) and the end (terminate). Check
	// the session now: if it has expired, stop before anything is created, instead of finding out
	// at cleanup time and leaving an instance running.
	if runShell("aws sts get-caller-identity --query Account --output text") == "" {
		t.Fatal("AWS credentials are not valid (for SSO: aws sso login --profile <profile>, and export AWS_PROFILE)")
	}

	host := &testresources.SumoHostMetricsInstance{
		Cfg:   sumoSearchCfg(),
		Name:  "awso-hostmetrics-" + testresources.RandHex(),
		Token: token,
	}
	vars := hostMetricsFieldsOnly(true)

	// Register the cleanup BEFORE creating anything. Create launches the EC2 instance first and
	// then waits for the collector; if that wait fails (t.Fatalf), deferred calls registered after
	// it would be skipped and the instance would be left running. Delete is a no-op for whatever
	// was not created yet.
	defer test_structure.RunTestStage(t, "cleanup_prereq", func() {
		host.Delete(t)
	})
	test_structure.RunTestStage(t, "pre_req", func() {
		host.Create(t)
		host.WaitForMetrics(t, hostMetricsWaitDelays)
	})

	// Before the apply the source carries none of the fields.
	managed := []string{"account", "accountid", "Namespace"}
	for _, k := range managed {
		assert.NotContains(t, host.Fields(t), k, "[hostmetrics] precondition: field %q must not exist yet", k)
	}

	test_structure.RunTestStage(t, "deploy", func() {
		counts := deployTerraform(t, workingDir, vars, "")
		testresources.AssertResourceCounts(t, counts)
	})
	// The destroy_removes_fields stage below is itself the terraform destroy (it has to run mid-test to
	// check what destroy does to the source). This deferred cleanup only matters when the test stops
	// before that stage; running destroy a second time would fail loading the already-deleted state.
	destroyed := false
	defer test_structure.RunTestStage(t, "cleanup", func() {
		if destroyed {
			t.Log("[hostmetrics] terraform destroy already ran in destroy_removes_fields; nothing to clean up")
			return
		}
		destroyTerraform(t, workingDir)
	})

	test_structure.RunTestStage(t, "health", func() {
		testresources.AssertResourceExistence(t, workingDir, testresources.ExpectedResources(vars))
	})

	test_structure.RunTestStage(t, "fields_added", func() {
		got := host.Fields(t)
		assert.Equal(t, "AWS/EC2", got["Namespace"], "[hostmetrics] Namespace field")
		assert.Equal(t, getProperty("aws_account_alias"), got["account"], "[hostmetrics] account field")
		assert.NotEmpty(t, got["accountid"], "[hostmetrics] accountid field")
		t.Logf("[hostmetrics] fields on source after apply: %v", got)
	})

	test_structure.RunTestStage(t, "replan_no_changes", func() {
		opts := test_structure.LoadTerraformOptions(t, workingDir)
		exit := terraform.PlanExitCode(t, opts)
		assert.Equal(t, 0, exit, "[hostmetrics] a second plan must show no changes (exit code 0)")
	})

	// A field the module does not manage must survive removal of the managed ones.
	test_structure.RunTestStage(t, "keep_unrelated_field", func() {
		host.SetField(t, "keepme", "yes")
	})

	test_structure.RunTestStage(t, "destroy_removes_fields", func() {
		destroyTerraform(t, workingDir)
		destroyed = true
		got := host.Fields(t)
		t.Logf("[hostmetrics] fields on source after destroy: %v", got)
		for _, k := range managed {
			assert.NotContains(t, got, k, "[hostmetrics] field %q must be removed on destroy", k)
		}
		assert.Equal(t, "yes", got["keepme"], "[hostmetrics] unrelated field must survive destroy")
	})
}
