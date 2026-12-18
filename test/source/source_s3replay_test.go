package source_test

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/SumoLogic/terraform-sumologic-aws-observability/test/testresources"
	"github.com/gruntwork-io/terratest/modules/terraform"
	test_structure "github.com/gruntwork-io/terratest/modules/test-structure"
	"github.com/stretchr/testify/assert"
)

// S3 auto replay tests for the Kinesis Firehose Log Source.
//
// With enable_s3_auto_replay on, Sumo Logic ingests the logs that Kinesis Firehose failed to deliver
// and stored in the bucket (under http-endpoint-failed/). The module (option is on by default):
//   - creates an IAM role + read-only policy + attachment that Sumo Logic assumes to read the bucket, and
//   - gives the Sumo Logic Kinesis log source an AWSRoleBasedAuthentication block and a KinesisLogPath.
//
//   - TestS3Replay_Plan only runs `terraform plan`; it creates nothing.
//   - TestS3Replay_SourceConfig deploys the Kinesis Firehose Log Source and reads the real Sumo source.

const kfLogsModule = `module.collection-module.module.kinesis_firehose_for_logs_module["kinesis_firehose_for_logs_module"]`

// The resources the integrations module creates only when S3 auto replay is on.
var s3ReplayResources = []string{
	kfLogsModule + `.aws_iam_role.sumologic_replay_role["sumologic_replay_role"]`,
	kfLogsModule + `.aws_iam_policy.sumologic_replay_policy["sumologic_replay_policy"]`,
	kfLogsModule + `.aws_iam_role_policy_attachment.sumologic_replay_policy_attach["sumologic_replay_policy_attach"]`,
}

// kfLogsOnly enables only the Kinesis Firehose Log Source, with S3 auto replay set as given.
//
// executeTest2 is the example's own switch for a deployment where the module creates no IAM role of its
// own (this source brings its own through the integrations module); it skips the "aws_iam_role" output,
// which would otherwise fail with "Unsupported attribute".
func kfLogsOnly(replay interface{}) map[string]interface{} {
	vars := map[string]interface{}{
		"collect_elb":               false,
		"collect_classic_lb":        false,
		"collect_cloudtrail":        false,
		"collect_logs_cloudwatch":   "Kinesis Firehose Log Source",
		"collect_metric_cloudwatch": "None",
		"create_collector":          true,
		"executeTest2":              true,
	}
	if replay != nil {
		vars["enable_s3_auto_replay"] = replay
	}
	return vars
}

// requireS3ReplayCreds skips the test unless the values the testSource example needs are set in
// examples/sourcemodule/testSource/main.auto.tfvars. It has its own name (not requireSumoCreds, which
// the host metrics tests define) so the two test files can live on different branches and still
// compile together.
func requireS3ReplayCreds(t *testing.T) {
	t.Helper()
	for _, k := range []string{"sumologic_access_id", "sumologic_access_key", "sumologic_organization_id", "sumologic_environment", "aws_account_alias"} {
		if getProperty(k) == "" {
			t.Skipf("%q is not set in examples/sourcemodule/testSource/main.auto.tfvars", k)
		}
	}
}

func planS3Replay(t *testing.T, vars map[string]interface{}) *terraform.PlanStruct {
	t.Helper()
	requireS3ReplayCreds(t)
	opts := terraform.WithDefaultRetryableErrors(t, &terraform.Options{
		TerraformDir: testSourceDir,
		Vars:         vars,
		NoColor:      true,
	})
	// NoLog: the plan JSON contains the Sumo access key.
	return terraform.InitAndPlanAndShowWithStructNoLogTempPlanFile(t, opts)
}

// TestS3Replay_Plan checks the on/off behaviour of S3 auto replay without creating anything:
//   - option not set: replay is ON by default, so the IAM role, policy and attachment are planned;
//   - option false: none of them is planned, the Kinesis log source itself still is.
//
// Not parallel: plan tests run `terraform init` in the shared testSource directory, and two
// concurrent inits corrupt .terraform/modules/modules.json.
func TestS3Replay_Plan(t *testing.T) {
	sourceAddr := kfLogsModule + ".sumologic_kinesis_log_source.source"

	t.Run("default_is_on", func(t *testing.T) {
		plan := planS3Replay(t, kfLogsOnly(nil)) // option left unset: the module default applies
		for _, addr := range s3ReplayResources {
			_, found := plan.ResourcePlannedValuesMap[addr]
			assert.True(t, found, "[s3replay] replay is on by default, expected to be planned: %s", addr)
		}
		_, found := plan.ResourcePlannedValuesMap[sourceAddr]
		assert.True(t, found, "[s3replay] the Kinesis log source must be planned: %s", sourceAddr)
	})

	t.Run("off_creates_no_replay_resources", func(t *testing.T) {
		plan := planS3Replay(t, kfLogsOnly(false))
		for _, addr := range s3ReplayResources {
			_, found := plan.ResourcePlannedValuesMap[addr]
			assert.False(t, found, "[s3replay] enable_s3_auto_replay=false must not plan: %s", addr)
		}
		for addr := range plan.ResourcePlannedValuesMap {
			assert.NotContains(t, addr, "sumologic_replay_", "[s3replay] unexpected replay resource: %s", addr)
		}
		_, found := plan.ResourcePlannedValuesMap[sourceAddr]
		assert.True(t, found, "[s3replay] the Kinesis log source must still be planned: %s", sourceAddr)
	})
}

// sumoSourcePath is the part of a Sumo Logic source's configuration that S3 replay sets.
type sumoSourcePath struct {
	Type           string `json:"type"`
	BucketName     string `json:"bucketName"`
	PathExpression string `json:"pathExpression"`
}

// TestS3Replay_SourceConfig deploys the Kinesis Firehose Log Source with S3 auto replay left at its
// default (on) and reads the created source from the Sumo Logic API. It checks that Sumo is set up to
// read the failed logs from the right bucket and path with the module's IAM role, and that the
// role exists in AWS. Everything is destroyed afterwards.
func TestS3Replay_SourceConfig(t *testing.T) {
	t.Parallel()
	workingDir := testSourceDir
	requireS3ReplayCreds(t)
	if getSumologicURL() == "" {
		t.Skip(`could not work out the Sumo Logic API URL: set "sumologic_environment" in examples/sourcemodule/testSource/main.auto.tfvars`)
	}
	if runShell("aws sts get-caller-identity --query Account --output text") == "" {
		t.Fatal("AWS credentials are not valid (for SSO: aws sso login --profile <profile>, and export AWS_PROFILE)")
	}

	vars := kfLogsOnly(nil) // option left unset: the module default (on) applies

	test_structure.RunTestStage(t, "deploy", func() {
		counts := deployTerraform(t, workingDir, vars, "")
		testresources.AssertResourceCounts(t, counts)
	})
	destroyed := false
	defer test_structure.RunTestStage(t, "cleanup", func() {
		if destroyed {
			return
		}
		destroyTerraform(t, workingDir)
	})

	test_structure.RunTestStage(t, "health", func() {
		// Not testresources.ExpectedResources(vars): for a Kinesis-logs-only deployment it lists the
		// collector without its ["collector"] index and the module-level IAM role/policy, which this
		// deployment does not create (the Kinesis source brings its own roles), so it reports them missing.
		expected := append([]string{
			`module.collection-module.sumologic_collector.collector["collector"]`,
			kfLogsModule + `.sumologic_kinesis_log_source.source`,
		}, s3ReplayResources...)
		testresources.AssertResourceExistence(t, workingDir, expected)
	})

	test_structure.RunTestStage(t, "source_has_replay_config", func() {
		opts := test_structure.LoadTerraformOptions(t, workingDir)

		collectorID := terraform.Output(t, opts, "sumologic_collector")
		sourceID := terraform.Output(t, opts, "sumologic_kinesis_firehose_for_logs_source")
		if collectorID == "" || sourceID == "" {
			t.Fatalf("[s3replay] missing outputs: collector=%q source=%q", collectorID, sourceID)
		}

		src := getSumoSource(t, collectorID, sourceID)
		path := src.Source.ThirdPartyRef.Resources[0].Path

		assert.Equal(t, "KinesisLogPath", path.Type, "[s3replay] source path type")
		assert.Equal(t, "http-endpoint-failed/*", path.PathExpression,
			"[s3replay] Sumo must read the failed-delivery prefix Firehose writes to")
		assert.NotEmpty(t, path.BucketName, "[s3replay] source must point at the failed-logs bucket")

		roleARN := src.Source.ThirdPartyRef.Resources[0].Authentication.RoleARN
		assert.Equal(t, "AWSRoleBasedAuthentication", src.Source.ThirdPartyRef.Resources[0].Authentication.Type,
			"[s3replay] source authentication type")
		assert.Contains(t, roleARN, "SumoLogic-Terraform-KinesisFirehoseLogs-Replay-",
			"[s3replay] source must use the replay IAM role the module created")

		// The role the source points at must really exist in AWS.
		roleName := roleARN[strings.LastIndex(roleARN, "/")+1:]
		assertIAMRoleExists(t, roleName)
		t.Logf("[s3replay] source %s reads s3://%s/%s with role %s", sourceID, path.BucketName, path.PathExpression, roleName)
	})

	test_structure.RunTestStage(t, "destroy", func() {
		destroyTerraform(t, workingDir)
		destroyed = true
	})
}

// sumoSourceResponse is the part of GET /collectors/{id}/sources/{id} used above.
type sumoSourceResponse struct {
	Source struct {
		ThirdPartyRef struct {
			Resources []struct {
				Path           sumoSourcePath `json:"path"`
				Authentication struct {
					Type    string `json:"type"`
					RoleARN string `json:"roleARN"`
				} `json:"authentication"`
			} `json:"resources"`
		} `json:"thirdPartyRef"`
	} `json:"source"`
}

func getSumoSource(t *testing.T, collectorID, sourceID string) sumoSourceResponse {
	t.Helper()
	cfg := sumoSearchCfg()
	url := fmt.Sprintf("%s/api/v1/collectors/%s/sources/%s", cfg.SumoBaseURL, collectorID, sourceID)
	req, _ := http.NewRequest("GET", url, nil)
	req.Header.Set("Accept", "application/json")
	req.SetBasicAuth(cfg.SumoAccessID, cfg.SumoAccessKey)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("[s3replay] GET source: %v", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 200 {
		t.Fatalf("[s3replay] GET source returned HTTP %d", resp.StatusCode)
	}
	var out sumoSourceResponse
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatalf("[s3replay] parse source: %v", err)
	}
	if len(out.Source.ThirdPartyRef.Resources) == 0 {
		t.Fatalf("[s3replay] source %s has no thirdPartyRef.resources: S3 replay is not configured", sourceID)
	}
	return out
}
