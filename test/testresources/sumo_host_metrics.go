package testresources

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"sort"
	"strings"
	"testing"
	"time"
)

// HostMetricsInstallTokenEnv is the environment variable holding a Sumo Logic
// Installation Token (Administration > Security > Installation Tokens).
// Tests that need a real Installed Collector skip when it is not set.
const HostMetricsInstallTokenEnv = "SUMO_INSTALL_TOKEN"

// HostMetricsInstallToken returns the installation token with all whitespace removed,
// so a pasted token with a trailing newline cannot break the installer command line.
func HostMetricsInstallToken() string {
	return strings.Join(strings.Fields(os.Getenv(HostMetricsInstallTokenEnv)), "")
}

// SumoHostMetricsInstance launches a small EC2 instance that installs the Sumo Logic
// Installed Collector, then adds a Host Metrics (SystemStats) source to that collector.
// It is the real prerequisite for the add_fields_to_host_metrics_sources feature, which only
// updates Host Metrics sources that already exist and recently reported for an EC2 instance.
type SumoHostMetricsInstance struct {
	Cfg        Config
	Name       string
	Token      string // Sumo Logic installation token
	InstallURL string // collector installer download URL; defaults to the US2 Linux installer

	instanceID  string
	collectorID string
	sourceID    string
}

func (h *SumoHostMetricsInstance) Create(t *testing.T) string {
	t.Helper()
	if h.Token == "" {
		t.Fatalf("[testresources] SumoHostMetricsInstance needs an installation token")
	}
	region := h.Cfg.region()

	ami := shellOutput(fmt.Sprintf(
		`aws ssm get-parameter --region %s --name /aws/service/ami-amazon-linux-latest/al2023-ami-kernel-default-x86_64 --query Parameter.Value --output text`,
		region,
	))
	if ami == "" || ami == "None" {
		t.Fatalf("[testresources] SumoHostMetricsInstance: could not resolve the Amazon Linux AMI in %s", region)
	}
	subnet := shellOutput(fmt.Sprintf(
		`aws ec2 describe-subnets --region %s --filters "Name=default-for-az,Values=true" --query 'Subnets[0].SubnetId' --output text`,
		region,
	))
	if subnet == "" || subnet == "None" {
		t.Fatalf("[testresources] SumoHostMetricsInstance: no default subnet in %s", region)
	}

	installURL := h.InstallURL
	if installURL == "" {
		installURL = "https://collectors.us2.sumologic.com/rest/download/linux/64"
	}
	// The installer command is deliberately a single line.
	userData := fmt.Sprintf("#!/bin/bash\n"+
		"curl -fSL -o /tmp/SumoCollector.sh %s\n"+
		"chmod +x /tmp/SumoCollector.sh\n"+
		"/tmp/SumoCollector.sh -q -Vsumo.token_and_url=%s -Vcollector.name=%s\n",
		installURL, h.Token, h.Name)
	userDataB64 := base64.StdEncoding.EncodeToString([]byte(userData))

	// t3.small: the collector runs a JVM; a t3.micro failed to install it in manual testing.
	id := shellOutput(fmt.Sprintf(
		`aws ec2 run-instances --region %s --image-id %s --instance-type t3.small --subnet-id %s `+
			`--user-data %s --metadata-options HttpTokens=required `+
			`--tag-specifications 'ResourceType=instance,Tags=[{Key=Name,Value=%s},{Key=purpose,Value=awso-test-host-metrics}]' `+
			`--query 'Instances[0].InstanceId' --output text`,
		region, ami, subnet, userDataB64, h.Name,
	))
	if id == "" || id == "None" {
		t.Fatalf("[testresources] SumoHostMetricsInstance: failed to launch EC2 instance")
	}
	h.instanceID = id
	t.Logf("[testresources] Launched EC2 instance %s (%s) for Host Metrics test", id, h.Name)

	h.waitForCollector(t)

	// Do not create the Host Metrics source the moment the collector registers. The collector loads
	// the instance's EC2 metadata (InstanceId, region, account, ...) shortly AFTER it registers, and a
	// source that starts before that does not get the EC2 tags: its series then carry no InstanceId,
	// and the module, which finds sources through InstanceId, would find nothing. In collector logs
	// the source started at :44 and the metadata was loaded at :59. This is the likely cause of runs
	// where InstanceId was missing; a source created minutes after registration had it.
	t.Logf("[testresources] waiting %v for the collector to load EC2 metadata before creating the source", hostMetricsSourceDelay)
	time.Sleep(hostMetricsSourceDelay)

	h.createHostMetricsSource(t)
	return id
}

// hostMetricsSourceDelay is how long to wait after the collector registers before the Host Metrics
// source is created (see Create).
const hostMetricsSourceDelay = 3 * time.Minute

// waitForCollector waits until the Installed Collector registers in Sumo and is alive.
func (h *SumoHostMetricsInstance) waitForCollector(t *testing.T) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Minute)
	for time.Now().Before(deadline) {
		out := shellOutput(fmt.Sprintf(
			`curl -s -u %s "%s/api/v1/collectors?limit=1000" | jq -r '.collectors[] | select(.name=="%s" and .alive==true) | .id' | head -1`,
			h.Cfg.sumoCreds(), h.Cfg.SumoBaseURL, h.Name,
		))
		if out != "" && out != "null" {
			h.collectorID = out
			t.Logf("[testresources] Installed Collector %q registered with id=%s", h.Name, out)
			return
		}
		time.Sleep(20 * time.Second)
	}
	t.Fatalf("[testresources] Installed Collector %q did not register within 10 minutes", h.Name)
}

func (h *SumoHostMetricsInstance) createHostMetricsSource(t *testing.T) {
	t.Helper()
	// SystemStats is the Host Metrics source type. The API requires 'interval' and only accepts
	// specific metric names.
	payload := fmt.Sprintf(
		`{"source":{"sourceType":"SystemStats","name":"%s-hostmetrics","category":"awso-test/hostmetrics","interval":15000,"metrics":["CPU_User","CPU_Sys","CPU_Idle","Mem_Used","Net_InPackets"]}}`,
		h.Name,
	)
	id := shellOutput(fmt.Sprintf(
		`curl -s -u %s -X POST -H "Content-Type: application/json" -d '%s' "%s/api/v1/collectors/%s/sources" | jq -r '.source.id // empty'`,
		h.Cfg.sumoCreds(), payload, h.Cfg.SumoBaseURL, h.collectorID,
	))
	if id == "" || id == "null" {
		t.Fatalf("[testresources] Failed to create Host Metrics source on collector %s", h.collectorID)
	}
	h.sourceID = id
	t.Logf("[testresources] Created Host Metrics source id=%s on collector %s", id, h.collectorID)
}

// WaitForMetrics waits until Host Metrics data tagged with this instance's ID is queryable.
// The module only discovers sources that reported in the last hour, so this must pass before apply.
//
// It waits in two phases so a failure says which part is missing:
//  1. any Host Metrics data from this collector (the collector is sending at all), then
//  2. data carrying InstanceId=<this instance>. The Host Metrics source adds InstanceId on EC2 by
//     itself, and the module finds sources through it. If it never shows up, the dimensions of the
//     series that did arrive are logged, to show what the collector tagged instead.
func (h *SumoHostMetricsInstance) WaitForMetrics(t *testing.T, delays []time.Duration) {
	t.Helper()
	search := &SumoSearchClient{Cfg: h.Cfg}

	byCollector := fmt.Sprintf("_contentType=HostMetrics _collector=%s", h.Name)
	if !search.MetricsHasDataWithBackoff(t, byCollector, delays) {
		t.Fatalf("[testresources] collector %q sent no Host Metrics at all; check the instance and the source", h.Name)
	}
	t.Logf("[testresources] collector %q is sending Host Metrics; waiting for the InstanceId tag", h.Name)

	byInstance := fmt.Sprintf("_contentType=HostMetrics InstanceId=%s", h.instanceID)
	if !search.MetricsHasDataWithBackoff(t, byInstance, delays) {
		h.logSeriesDimensions(t)
		t.Fatalf("[testresources] Host Metrics arrive from collector %q but none carry InstanceId=%s; "+
			"the module finds sources through that tag, so it would find nothing to update", h.Name, h.instanceID)
	}
}

// logSeriesDimensions logs which dimensions the Host Metrics series of this collector carry,
// to explain a missing InstanceId. It prints dimension names and a few harmless values only.
func (h *SumoHostMetricsInstance) logSeriesDimensions(t *testing.T) {
	t.Helper()
	now := time.Now().UTC()
	body := fmt.Sprintf(`{"query":[{"query":"_contentType=HostMetrics _collector=%s","rowId":"A"}],"startTime":%d,"endTime":%d,"requestedDataPoints":600,"maxDataPoints":800}`,
		h.Name, now.Add(-60*time.Minute).UnixMilli(), now.UnixMilli())
	req, _ := http.NewRequest("POST", h.Cfg.SumoBaseURL+"/api/v1/metrics/results", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.SetBasicAuth(h.Cfg.SumoAccessID, h.Cfg.SumoAccessKey)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Logf("[testresources] diagnostic: metrics request failed: %v", err)
		return
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 200 {
		t.Logf("[testresources] diagnostic: metrics request returned HTTP %d", resp.StatusCode)
		return
	}
	var out struct {
		Response []struct {
			Results []struct {
				Metric struct {
					Dimensions []struct {
						Key   string `json:"key"`
						Value string `json:"value"`
					} `json:"dimensions"`
				} `json:"metric"`
			} `json:"results"`
		} `json:"response"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Logf("[testresources] diagnostic: could not parse the metrics response: %v", err)
		return
	}

	keys := map[string]bool{}
	series := 0
	for _, r := range out.Response {
		for _, res := range r.Results {
			series++
			for _, d := range res.Metric.Dimensions {
				keys[d.Key] = true
			}
		}
	}
	names := make([]string, 0, len(keys))
	for k := range keys {
		names = append(names, k)
	}
	sort.Strings(names)
	t.Logf("[testresources] diagnostic: %d series from collector %q; dimensions present: %v", series, h.Name, names)
	t.Logf("[testresources] diagnostic: InstanceId present: %v, region present: %v, accountid present: %v",
		keys["InstanceId"], keys["region"], keys["AccountId"] || keys["accountid"])
}

// Fields returns the current fields of the Host Metrics source.
func (h *SumoHostMetricsInstance) Fields(t *testing.T) map[string]string {
	t.Helper()
	req, _ := http.NewRequest("GET",
		fmt.Sprintf("%s/api/v1/collectors/%s/sources/%s", h.Cfg.SumoBaseURL, h.collectorID, h.sourceID), nil)
	req.Header.Set("Accept", "application/json")
	req.SetBasicAuth(h.Cfg.SumoAccessID, h.Cfg.SumoAccessKey)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("[testresources] GET Host Metrics source: %v", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 200 {
		t.Fatalf("[testresources] GET Host Metrics source: HTTP %d", resp.StatusCode)
	}
	var out struct {
		Source struct {
			Fields map[string]string `json:"fields"`
		} `json:"source"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatalf("[testresources] parse Host Metrics source: %v", err)
	}
	if out.Source.Fields == nil {
		return map[string]string{}
	}
	return out.Source.Fields
}

// SetField adds one field to the source by hand (used to prove unrelated fields survive removal).
func (h *SumoHostMetricsInstance) SetField(t *testing.T, key, value string) {
	t.Helper()
	url := fmt.Sprintf("%s/api/v1/collectors/%s/sources/%s", h.Cfg.SumoBaseURL, h.collectorID, h.sourceID)

	// Read the source as it is now (with its ETag), change only "fields", and send the whole object
	// back with If-Match. A hand-built payload is rejected: the API needs the full source.
	getReq, _ := http.NewRequest("GET", url, nil)
	getReq.Header.Set("Accept", "application/json")
	getReq.SetBasicAuth(h.Cfg.SumoAccessID, h.Cfg.SumoAccessKey)
	getResp, err := http.DefaultClient.Do(getReq)
	if err != nil {
		t.Fatalf("[testresources] SetField %s: GET source: %v", key, err)
	}
	defer getResp.Body.Close()
	body, _ := io.ReadAll(getResp.Body)
	if getResp.StatusCode != 200 {
		t.Fatalf("[testresources] SetField %s: GET source returned HTTP %d", key, getResp.StatusCode)
	}
	etag := getResp.Header.Get("ETag")

	var src map[string]interface{}
	if err := json.Unmarshal(body, &src); err != nil {
		t.Fatalf("[testresources] SetField %s: parse source: %v", key, err)
	}
	inner, _ := src["source"].(map[string]interface{})
	if inner == nil {
		t.Fatalf("[testresources] SetField %s: unexpected source response", key)
	}
	fields, _ := inner["fields"].(map[string]interface{})
	if fields == nil {
		fields = map[string]interface{}{}
	}
	fields[key] = value
	inner["fields"] = fields
	payload, _ := json.Marshal(src)

	putReq, _ := http.NewRequest("PUT", url, strings.NewReader(string(payload)))
	putReq.Header.Set("Content-Type", "application/json")
	putReq.Header.Set("Accept", "application/json")
	putReq.Header.Set("If-Match", etag)
	putReq.SetBasicAuth(h.Cfg.SumoAccessID, h.Cfg.SumoAccessKey)
	putResp, err := http.DefaultClient.Do(putReq)
	if err != nil {
		t.Fatalf("[testresources] SetField %s: PUT source: %v", key, err)
	}
	defer putResp.Body.Close()
	if putResp.StatusCode != 200 {
		msg, _ := io.ReadAll(putResp.Body)
		t.Fatalf("[testresources] SetField %s: PUT returned HTTP %d: %s", key, putResp.StatusCode, strings.TrimSpace(string(msg)))
	}
}

// Delete removes the Installed Collector (and with it the Host Metrics source) and terminates the
// EC2 instance. It reports what actually happened: a failed delete or terminate (for example an
// expired AWS session) is logged as an error with the leftover resource, not as a success.
func (h *SumoHostMetricsInstance) Delete(t *testing.T) {
	if h.collectorID != "" {
		// Deleting the collector deletes its sources.
		code := shellOutput(fmt.Sprintf(`curl -s -o /dev/null -w "%%{http_code}" -u %s -X DELETE "%s/api/v1/collectors/%s"`,
			h.Cfg.sumoCreds(), h.Cfg.SumoBaseURL, h.collectorID))
		if code == "200" {
			t.Logf("[testresources] Deleted Installed Collector id=%s", h.collectorID)
		} else {
			t.Errorf("[testresources] LEFTOVER: could not delete Installed Collector id=%s (HTTP %q); delete it by hand", h.collectorID, code)
		}
	}
	if h.instanceID != "" {
		state := shellOutput(fmt.Sprintf(
			`aws ec2 terminate-instances --region %s --instance-ids %s --query 'TerminatingInstances[0].CurrentState.Name' --output text`,
			h.Cfg.region(), h.instanceID))
		if state == "shutting-down" || state == "terminated" {
			t.Logf("[testresources] Terminated EC2 instance %s (%s)", h.instanceID, state)
		} else {
			t.Errorf("[testresources] LEFTOVER: could not terminate EC2 instance %s in %s (got %q); terminate it by hand",
				h.instanceID, h.Cfg.region(), state)
		}
	}
}

func (h *SumoHostMetricsInstance) ID() string          { return h.instanceID }
func (h *SumoHostMetricsInstance) CollectorID() string { return h.collectorID }
func (h *SumoHostMetricsInstance) SourceID() string    { return h.sourceID }
