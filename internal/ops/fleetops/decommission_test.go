package fleetops

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/awscreds"
	"github.com/junioryono/billet/internal/awssig"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/provider"
	"github.com/junioryono/billet/internal/provider/ec2"
	"github.com/junioryono/billet/internal/state"
)

// decommissionConfig writes a minimal ec2-node config pointed at `endpoint`, with a
// state directory carrying a minted deployment id (unless mintID is false), and
// returns the config path. Compute-only (no ebs_s3), which is enough to exercise
// the instance-teardown flow; the cache purge is unit-tested against the store.
func decommissionConfig(t *testing.T, endpoint string, mintID bool) string {
	t.Helper()

	stateDir := t.TempDir()
	if mintID {
		if _, err := state.DeploymentID(stateDir); err != nil {
			t.Fatalf("mint deployment id: %v", err)
		}
	}

	configPath := filepath.Join(t.TempDir(), "billet.yaml")
	body := `
node:
  server_addr: 127.0.0.1:7717
  provider: ec2
  state_dir: ` + stateDir + `
  max_vcpu: 64
  max_memory: 256GiB
  ec2:
    region: us-west-2
    endpoint: ` + endpoint + `
    subnet_id: subnet-0abc
    security_group_ids: [sg-0abc]
    instance_types:
      - type: c7i.2xlarge
        vcpu: 8
        memory: 16GiB
        price_usd_per_hour: 0.34
`
	if err := os.WriteFile(configPath, []byte(body), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}

	return configPath
}

// A NON-EC2 CONFIG has no out-of-Terraform resources for decommission to remove.
func TestDecommissionRefusesANonEC2Config(t *testing.T) {
	configPath := filepath.Join(t.TempDir(), "billet.yaml")
	body := `
node:
  server_addr: 127.0.0.1:7717
  provider: docker
`
	if err := os.WriteFile(configPath, []byte(body), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}

	err := Decommission(t.Context(), processEnv(), []string{"--config", configPath})
	if err == nil || !strings.Contains(err.Error(), "this config has neither") {
		t.Fatalf("decommission did not refuse a non-ec2 config: %v", err)
	}
}

// metalDecommissionConfig writes a Firecracker node's config on AWS metal, with its
// site's ebs-s3 store and a minted deployment id, and returns its path.
func metalDecommissionConfig(t *testing.T) string {
	t.Helper()

	stateDir := t.TempDir()
	if _, err := state.DeploymentID(stateDir); err != nil {
		t.Fatalf("mint deployment id: %v", err)
	}

	configPath := filepath.Join(t.TempDir(), "billet.yaml")
	body := `
node:
  server_addr: 127.0.0.1:7717
  provider: firecracker
  state_dir: ` + stateDir + `
  site: aws-us-west-2a
  ebs_s3:
    region: us-west-2
    availability_zone: us-west-2a
    bucket: billet-cache-example
  firecracker:
    kernel_image: /var/lib/billet/kernels/vmlinux
    bridge: billet0
  ceph:
    image_pool: billet-images
    cache_pool: billet-cache
`
	if err := os.WriteFile(configPath, []byte(body), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}

	return configPath
}

// A METAL SITE'S CACHE IS DECOMMISSIONED FROM ITS NODE'S CONFIG, with no instances of its
// own to list: its host is the pool's. Without --yes it reports and touches nothing.
func TestDecommissionPurgesAMetalSitesCacheAlone(t *testing.T) {
	configPath := metalDecommissionConfig(t)
	asked := 0
	none := func(_ context.Context, owner, region, endpoint string, _ awscreds.Source) (
		[]*provider.Instance, []ec2.HostRecord, error,
	) {
		asked++
		if owner == "" || region != "us-west-2" || endpoint != "" {
			return nil, nil, fmt.Errorf("the compute was listed for owner %q in %q at %q", owner, region, endpoint)
		}

		return []*provider.Instance{}, []ec2.HostRecord{}, nil
	}

	var err error
	out := capture(t, func() {
		err = decommission(t.Context(), processEnv(), []string{"--config", configPath}, none)
	})
	if err != nil {
		t.Fatalf("decommission of a metal node's config: %v", err)
	}
	if !strings.Contains(out, "would purge the ebs-s3 cache") {
		t.Errorf("the metal node's cache was not reported:\n%s", out)
	}
	if asked != 1 {
		t.Errorf("the pool hosts were asked about %d times before the purge, want once", asked)
	}
	if strings.Contains(out, "instance") {
		t.Errorf("a metal node's decommission spoke of instances:\n%s", out)
	}

	// WITHOUT --yes, so a mutant that dropped the refusal reports a dry run rather than
	// purging a real bucket under this machine's own credentials.
	err = decommission(t.Context(), processEnv(), []string{"--config", configPath, "--terminate-instances"}, none)
	if err == nil || !strings.Contains(err.Error(), "--terminate-instances") {
		t.Fatalf("--terminate-instances on a metal node was answered %v", err)
	}
}

// A SITE'S CACHE IS NOT PURGED WHILE ANY OF THE DEPLOYMENT'S COMPUTE IS LEFT: a job on
// a pool host, or on an ec2 node's instance at the same site, may be reading objects no
// clone lease names. A list that could not be read refuses too.
func TestDecommissionRefusesAMetalSiteWithComputeLeft(t *testing.T) {
	configPath := metalDecommissionConfig(t)

	for name, tc := range map[string]struct {
		jobs  []*provider.Instance
		hosts []ec2.HostRecord
		err   error
		want  string
	}{
		"a pool host left": {hosts: []ec2.HostRecord{{ID: "i-0123456789abcdef0", State: "stopped", Order: "p1"}},
			want: "0 job instance(s), 1 pool host(s) and 0 configured node host(s) of this deployment are not terminated"},
		"a job instance left": {jobs: []*provider.Instance{{ID: "i-0fedcba987654321f", Name: "billet-l1"}},
			want: "1 job instance(s), 0 pool host(s) and 0 configured node host(s) of this deployment are not terminated"},
		"a configured node left": {hosts: []ec2.HostRecord{{ID: "i-0aaaabbbbccccdddd", State: "stopped"}},
			want: "0 job instance(s), 0 pool host(s) and 1 configured node host(s) of this deployment are not " +
				"terminated"},
		"a list that failed": {err: errors.New("UnauthorizedOperation"),
			want: "must all be gone before its site's cache is purged"},
	} {
		reader := func(context.Context, string, string, string, awscreds.Source) (
			[]*provider.Instance, []ec2.HostRecord, error,
		) {
			return tc.jobs, tc.hosts, tc.err
		}
		var err error
		out := capture(t, func() {
			err = decommission(t.Context(), processEnv(), []string{"--config", configPath, "--yes"}, reader)
		})
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: decommission answered %v; want a refusal saying %q", name, err, tc.want)
		}
		for _, h := range tc.hosts {
			if h.Order == "" && !strings.Contains(out, h.ID+" ("+h.State+", a configured node's own, tagged "+
				ec2.NodeOwnerTagKey+")") {
				t.Errorf("%s: the configured node's instance %s was not named:\n%s", name, h.ID, out)
			}
		}
		if strings.Contains(out, "purge") {
			t.Errorf("%s: the cache was reached with compute unaccounted for:\n%s", name, out)
		}
	}
}

// AN EC2 NODE AT A SITE A POOL SHARES DOES NOT PURGE IT under the pool's hosts: with its
// own instances gone, a pool host still running refuses the purge, asked at the ec2
// node's own endpoint.
func TestDecommissionOfAnEC2SiteRefusesWhileAPoolHostIsLeft(t *testing.T) {
	t.Setenv("AWS_ACCESS_KEY_ID", "AKIDEXAMPLE")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "secret")

	endpoint := fakeEC2With(t, fakeEC2Topology{accept: "AKIDEXAMPLE"}) // no job instances
	configPath := decommissionConfig(t, endpoint, true)
	body, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatal(err)
	}
	withCache := strings.Replace(string(body), "  ec2:\n", "  site: aws-us-west-2a\n  ebs_s3:\n    region: us-west-2\n"+
		"    availability_zone: us-west-2a\n    bucket: billet-cache-example\n  ec2:\n", 1)
	if err := os.WriteFile(configPath, []byte(withCache), 0o600); err != nil {
		t.Fatal(err)
	}

	asked := ""
	reader := func(_ context.Context, _, _, at string, _ awscreds.Source) ([]*provider.Instance, []ec2.HostRecord, error) {
		asked = at
		if at == "" {
			return nil, nil, errors.New("asked at the region's own endpoint, not the node's")
		}

		return []*provider.Instance{{ID: "i-job-gone-by-now"}},
			[]ec2.HostRecord{{ID: "i-0123456789abcdef0", State: "running", Order: "p1"}}, nil
	}
	out := capture(t, func() {
		err = decommission(t.Context(), processEnv(), []string{"--config", configPath, "--yes"}, reader)
	})
	if err == nil || !strings.Contains(err.Error(), "0 job instance(s), 1 pool host(s)") {
		t.Fatalf("an ec2 site's decommission with a pool host left answered %v", err)
	}
	if asked != endpoint {
		t.Errorf("the pool's hosts were asked at %q, want the ec2 node's own endpoint %q", asked, endpoint)
	}
	if strings.Contains(out, "purge") {
		t.Errorf("the cache was reached with a pool host left:\n%s", out)
	}
}

// WITHOUT A RESOLVABLE IDENTITY decommission cannot tell which resources are this
// deployment's, so it refuses rather than risk touching another deployment's.
func TestDecommissionRefusesWithoutIdentity(t *testing.T) {
	t.Setenv("AWS_ACCESS_KEY_ID", "AKIDEXAMPLE")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "secret")

	endpoint := fakeEC2With(t, fakeEC2Topology{accept: "AKIDEXAMPLE"})
	configPath := decommissionConfig(t, endpoint, false) // no minted id

	err := Decommission(t.Context(), processEnv(), []string{"--config", configPath})
	if err == nil || !strings.Contains(err.Error(), "cannot resolve this deployment's identity") {
		t.Fatalf("decommission did not refuse without an identity: %v", err)
	}
}

// LIVE INSTANCES ARE FATAL without --terminate-instances: they may be running jobs.
func TestDecommissionRefusesLiveInstancesWithoutForce(t *testing.T) {
	t.Setenv("AWS_ACCESS_KEY_ID", "AKIDEXAMPLE")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "secret")

	endpoint := fakeEC2With(t, fakeEC2Topology{
		accept:    "AKIDEXAMPLE",
		instances: []fakeInstance{{id: "i-abc123", name: "billet-job1"}},
	})
	configPath := decommissionConfig(t, endpoint, true)

	var err error
	out := capture(t, func() { err = Decommission(t.Context(), processEnv(), []string{"--config", configPath, "--yes"}) })
	if err == nil || !strings.Contains(err.Error(), "still live") {
		t.Fatalf("decommission did not refuse live instances: %v", err)
	}
	if !strings.Contains(out, "i-abc123") {
		t.Errorf("did not report the live instance:\n%s", out)
	}
}

// WITHOUT --yes decommission only reports, deleting nothing.
func TestDecommissionReportsWithoutYes(t *testing.T) {
	t.Setenv("AWS_ACCESS_KEY_ID", "AKIDEXAMPLE")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "secret")

	endpoint := fakeEC2With(t, fakeEC2Topology{accept: "AKIDEXAMPLE"}) // no instances
	configPath := decommissionConfig(t, endpoint, true)

	var err error
	out := capture(t, func() { err = Decommission(t.Context(), processEnv(), []string{"--config", configPath}) })
	if err != nil {
		t.Fatalf("decommission report: %v", err)
	}
	if !strings.Contains(out, "none running for this deployment") {
		t.Errorf("did not report an empty fleet:\n%s", out)
	}
	if !strings.Contains(out, "nothing was deleted") {
		t.Errorf("did not say nothing was deleted:\n%s", out)
	}
}

// --terminate-instances --yes actually tears the leftover instances down.
func TestDecommissionTerminatesWithForceAndYes(t *testing.T) {
	t.Setenv("AWS_ACCESS_KEY_ID", "AKIDEXAMPLE")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "secret")

	rec := &runRecorder{}
	endpoint := fakeEC2With(t, fakeEC2Topology{
		accept:    "AKIDEXAMPLE",
		instances: []fakeInstance{{id: "i-xyz789", name: "billet-job1"}},
		runRec:    rec,
	})
	configPath := decommissionConfig(t, endpoint, true)

	var err error
	out := capture(t, func() {
		err = Decommission(t.Context(), processEnv(), []string{
			"--config", configPath, "--terminate-instances", "--yes",
		})
	})
	if err != nil {
		t.Fatalf("decommission terminate: %v", err)
	}
	if !strings.Contains(out, "i-xyz789 terminated") {
		t.Errorf("did not report the termination:\n%s", out)
	}
	found := false
	for _, b := range rec.all() {
		if strings.Contains(b, "TerminateInstances") && strings.Contains(b, "i-xyz789") {
			found = true
		}
	}
	if !found {
		t.Error("the terminate never reached the API")
	}
}

// --terminate-instances is destructive, so it also needs --yes.
func TestDecommissionTerminateNeedsYes(t *testing.T) {
	t.Setenv("AWS_ACCESS_KEY_ID", "AKIDEXAMPLE")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "secret")

	rec := &runRecorder{}
	endpoint := fakeEC2With(t, fakeEC2Topology{
		accept:    "AKIDEXAMPLE",
		instances: []fakeInstance{{id: "i-xyz789", name: "billet-job1"}},
		runRec:    rec,
	})
	configPath := decommissionConfig(t, endpoint, true)

	var err error
	capture(t, func() {
		err = Decommission(t.Context(), processEnv(), []string{"--config", configPath, "--terminate-instances"})
	})
	if err == nil || !strings.Contains(err.Error(), "needs --yes") {
		t.Fatalf("--terminate-instances without --yes was not refused: %v", err)
	}
	if len(rec.all()) != 0 {
		t.Error("an instance was terminated without --yes")
	}
}

// sentinelCreds records whether it was ever asked for credentials, so a test can
// prove the cache purge path never runs without --yes.
type sentinelCreds struct{ reached *bool }

func (s sentinelCreds) Credentials(context.Context) (awssig.Credentials, error) {
	*s.reached = true

	return awssig.Credentials{}, errors.New("credentials must not be resolved without --yes")
}

// THE CACHE --yes GATE: without --yes, decommissionCache reports only and never
// builds the store or resolves credentials. (The command tests are compute-only,
// so this exercises the guard directly.)
func TestDecommissionCacheYesGate(t *testing.T) {
	cfg := &config.Config{Node: &config.NodeConfig{
		Provider: config.ProviderEC2,
		Site:     "home",
		EBSS3: &config.EBSS3Config{
			Region: "us-west-2", AvailabilityZone: "us-west-2a", Bucket: "billet-cache-x",
		},
	}}

	reached := false
	var err error
	out := capture(t, func() {
		err = decommissionCache(t.Context(), processEnv(), cfg, "deployment", sentinelCreds{&reached}, false)
	})
	if err != nil {
		t.Fatalf("decommissionCache without --yes errored: %v", err)
	}
	if !strings.Contains(out, "would purge") {
		t.Errorf("did not report the cache would be purged:\n%s", out)
	}
	if reached {
		t.Error("decommissionCache resolved credentials / touched the store without --yes")
	}
}

// A SITE'S COMPUTE IS READ FROM EC2 BY EACH OF ITS TAGS, a configured node's own instance
// by the deployment's node-owner tag beside the pool's hosts and the job instances, and a
// listing of it that fails is no listing: the purge is refused, never read as none.
func TestLiveComputeListsAConfiguredNodesOwnInstance(t *testing.T) {
	t.Parallel()
	for name, failed := range map[string]bool{"listed": false, "a listing that failed": true} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if err := r.ParseForm(); err != nil || r.Form.Get("Action") != "DescribeInstances" {
				http.Error(w, "unexpected request", http.StatusBadRequest)

				return
			}
			body := ""
			if r.Form.Get("Filter.1.Name") == "tag:"+ec2.NodeOwnerTagKey && r.Form.Get("Filter.1.Value.1") == "dep-1" {
				if failed {
					w.WriteHeader(http.StatusForbidden)
					writeXML(t, w, `<Response><Errors><Error><Code>UnauthorizedOperation</Code><Message>denied</Message>`+
						`</Error></Errors></Response>`)

					return
				}
				body = `<item><instancesSet><item><instanceId>i-0aaaabbbbccccdddd</instanceId>` +
					`<instanceState><name>running</name></instanceState><tagSet><item><key>` + ec2.NodeOwnerTagKey +
					`</key><value>dep-1</value></item></tagSet></item></instancesSet></item>`
			}
			writeXML(t, w, `<DescribeInstancesResponse><reservationSet>`+body+`</reservationSet></DescribeInstancesResponse>`)
		}))
		t.Cleanup(srv.Close)
		_, hosts, err := liveCompute(t.Context(), "dep-1", "us-west-2", srv.URL,
			awscreds.Static{AccessKeyID: "AKID", SecretAccessKey: "s"})
		switch {
		case failed && (err == nil || !strings.Contains(err.Error(), "UnauthorizedOperation")):
			t.Errorf("%s: answered %+v, %v; want the node-owner listing's refusal", name, hosts, err)
		case !failed && (err != nil || len(hosts) != 1 || hosts[0].ID != "i-0aaaabbbbccccdddd" || hosts[0].Order != ""):
			t.Errorf("%s: answered %+v, %v; want the configured node's instance, with no order", name, hosts, err)
		}
	}
}
