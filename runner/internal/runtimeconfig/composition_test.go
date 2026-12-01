package runtimeconfig

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"math/big"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestRenderedRunnerFixturePassesProductionComposition(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("testdata", "runner-environment.json"))
	if err != nil {
		t.Fatal(err)
	}
	var environment map[string]string
	if err := json.Unmarshal(data, &environment); err != nil {
		t.Fatal(err)
	}
	identity := t.TempDir()
	certificate, key, ca := issueTestIdentity(t, "runner-conformance")
	certificatePath := filepath.Join(identity, "runner.crt")
	keyPath := filepath.Join(identity, "runner.key")
	caPath := filepath.Join(identity, "runner-ca.crt")
	for path, value := range map[string][]byte{certificatePath: certificate, keyPath: key, caPath: ca} {
		if err := os.WriteFile(path, value, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	environment["SECONDBOX_RUNNER_EGRESS_CONTEXT_CONFIG"] = writeRuntimeContextConfig(t)
	environment["SECONDBOX_RUNNER_CREDENTIAL"] = strings.Repeat("c", 48)
	environment["SECONDBOX_RUNNER_CLIENT_CERTIFICATE"] = certificatePath
	environment["SECONDBOX_RUNNER_CLIENT_KEY"] = keyPath
	environment["SECONDBOX_RUNNER_CONTROL_PLANE_CA"] = caPath
	for name, value := range environment {
		t.Setenv(name, value)
	}
	composition, err := LoadFromEnvironment(false)
	if err != nil {
		t.Fatal(err)
	}
	if composition.Protocol.RunnerID != "runner-conformance" || composition.Firecracker == nil || composition.Connector == nil ||
		!slices.Equal(composition.Protocol.SupportedEgressContexts, []string{"tenant-a", "tenant-b"}) {
		t.Fatalf("composition = %#v", composition)
	}
	if err := composition.Connector.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Unsetenv("SECONDBOX_RUNNER_LOG_DIR"); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadFromEnvironment(false); err == nil || !strings.Contains(err.Error(), "SECONDBOX_RUNNER_LOG_DIR") {
		t.Fatalf("missing entrypoint setting error = %v", err)
	}
}

// The gVisor fixture is rendered by secondbox-deploy for a remote gVisor
// Runner; deployconfig keeps it equal to its resolved model.
func TestRenderedGVisorRunnerFixturePassesProductionComposition(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("testdata", "runner-environment-gvisor.json"))
	if err != nil {
		t.Fatal(err)
	}
	var environment map[string]string
	if err := json.Unmarshal(data, &environment); err != nil {
		t.Fatal(err)
	}
	identity := t.TempDir()
	certificate, key, ca := issueTestIdentity(t, "runner-conformance")
	certificatePath := filepath.Join(identity, "runner.crt")
	keyPath := filepath.Join(identity, "runner.key")
	caPath := filepath.Join(identity, "runner-ca.crt")
	for path, value := range map[string][]byte{certificatePath: certificate, keyPath: key, caPath: ca} {
		if err := os.WriteFile(path, value, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	environment["SECONDBOX_RUNNER_EGRESS_CONTEXT_CONFIG"] = writeRuntimeContextConfig(t)
	environment["SECONDBOX_RUNNER_CREDENTIAL"] = strings.Repeat("c", 48)
	environment["SECONDBOX_GVISOR_MATERIALIZATION_DIGEST"] = "sha256:" + strings.Repeat("a", 64)
	environment["SECONDBOX_RUNNER_CLIENT_CERTIFICATE"] = certificatePath
	environment["SECONDBOX_RUNNER_CLIENT_KEY"] = keyPath
	environment["SECONDBOX_RUNNER_CONTROL_PLANE_CA"] = caPath
	for name, value := range environment {
		t.Setenv(name, value)
	}
	composition, err := LoadFromEnvironment(false)
	if err != nil {
		t.Fatal(err)
	}
	if composition.BackendKind != "gvisor" || composition.GVisor == nil || composition.Firecracker != nil ||
		composition.GVisor.NetworkProfile != 3 || composition.GVisor.MaximumInstances != 8 ||
		composition.WorkspaceTemplateCapacityBytes != 8<<30 {
		t.Fatalf("composition = %#v", composition)
	}
	if err := composition.Connector.Close(); err != nil {
		t.Fatal(err)
	}
}

func issueTestIdentity(t *testing.T, runnerID string) ([]byte, []byte, []byte) {
	t.Helper()
	caKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	caTemplate := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "test CA"}, NotBefore: now.Add(-time.Minute), NotAfter: now.Add(time.Hour), IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}
	caDER, err := x509.CreateCertificate(rand.Reader, caTemplate, caTemplate, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	clientKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	identityURI, err := url.Parse("spiffe://secondbox/runner/" + runnerID)
	if err != nil {
		t.Fatal(err)
	}
	clientTemplate := &x509.Certificate{SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: runnerID}, NotBefore: now.Add(-time.Minute), NotAfter: now.Add(time.Hour), KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}, URIs: []*url.URL{identityURI}}
	clientDER, err := x509.CreateCertificate(rand.Reader, clientTemplate, caTemplate, &clientKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: clientDER}), pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(clientKey)}), pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER})
}

func TestLoadGVisorCompositionRequiresCompleteEnvironment(t *testing.T) {
	complete := map[string]string{
		"SECONDBOX_GVISOR_RUNSC_PATH":                        "/opt/secondbox/bin/runsc",
		"SECONDBOX_GVISOR_AGENT_PATH":                        "/opt/secondbox/bin/secondbox-guest-agent",
		"SECONDBOX_GVISOR_FLAT_ROOT_PATH":                    "/var/lib/secondbox/gvisor/flat-root",
		"SECONDBOX_GVISOR_MATERIALIZATION_PATH":              "/var/lib/secondbox/gvisor/materialization.json",
		"SECONDBOX_GVISOR_RUNTIME_DIR":                       "/run/secondbox/gvisor",
		"SECONDBOX_GVISOR_MATERIALIZATION_DIGEST":            "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		"SECONDBOX_GVISOR_MAXIMUM_VCPUS":                     "8",
		"SECONDBOX_GVISOR_MAXIMUM_MEMORY_BYTES":              "17179869184",
		"SECONDBOX_GVISOR_MAXIMUM_DISK_BYTES":                "107374182400",
		"SECONDBOX_GVISOR_MAXIMUM_INSTANCES":                 "8",
		"SECONDBOX_GVISOR_MAXIMUM_OPERATIONS":                "64",
		"SECONDBOX_GVISOR_WORKSPACE_TEMPLATE_CAPACITY_BYTES": "8589934592",
		"SECONDBOX_GVISOR_NETWORK_PROFILE":                   "0",
		"SECONDBOX_RUNNER_NETWORK_POLICY_MAX_DNS_PINS":       "17",
		"SECONDBOX_RUNNER_NETWORK_POLICY_MAX_DNS_TTL":        "47s",
		"SECONDBOX_RUNNER_NETWORK_POLICY_RUNNER_ADDRESSES":   "10.210.2.1,10.210.2.3",
		"SECONDBOX_RUNNER_NETWORK_POLICY_MANAGEMENT_CIDRS":   "10.211.0.0/16,192.168.50.0/24",
		"SECONDBOX_RUNNER_EGRESS_CONTEXT_CONFIG":             writeRuntimeContextConfig(t),
		"SECONDBOX_RUNNER_NETWORK_POLICY_DNS_UPSTREAM":       "10.201.0.10:53",
		"SECONDBOX_RUNNER_EXECUTION_IMAGE_CACHE_ROOT":        "/var/lib/secondbox-runner/execution-images",
		"SECONDBOX_RUNNER_EXECUTION_IMAGE_VERIFICATION_ROOT": "/var/lib/secondbox-runner/state/execution-image-verifications",
		"SECONDBOX_RUNNER_IMAGE_FETCHER_SOCKET":              "/run/secondbox-image-fetcher/fetcher.sock",
	}
	for name, value := range complete {
		t.Setenv(name, value)
	}
	composition, templateBytes, err := loadGVisorComposition()
	if err != nil {
		t.Fatal(err)
	}
	t.Run("physical storage admission", func(t *testing.T) {
		t.Setenv("SECONDBOX_RUNNER_STORAGE_ADMISSION_MODE", "physical")
		t.Setenv("SECONDBOX_RUNNER_STORAGE_PRESSURE_RECOVERY_PERCENT", "70")
		t.Setenv("SECONDBOX_RUNNER_STORAGE_PRESSURE_WARNING_PERCENT", "80")
		t.Setenv("SECONDBOX_RUNNER_STORAGE_PRESSURE_ADMISSION_DENY_PERCENT", "90")
		physical, _, err := loadGVisorComposition()
		if err != nil || physical.StorageAdmissionMode != "physical" || physical.StorageDenyPercent != 90 {
			t.Fatalf("physical composition = %#v, %v", physical, err)
		}
		t.Setenv("SECONDBOX_RUNNER_STORAGE_PRESSURE_ADMISSION_DENY_PERCENT", "80")
		if _, _, err := loadGVisorComposition(); err == nil {
			t.Fatal("invalid physical storage thresholds were accepted")
		}
		t.Setenv("SECONDBOX_RUNNER_STORAGE_ADMISSION_MODE", "none")
		if _, _, err := loadGVisorComposition(); err == nil {
			t.Fatal("invalid storage admission mode was accepted")
		}
	})
	if composition.RunscPath != complete["SECONDBOX_GVISOR_RUNSC_PATH"] ||
		composition.RuntimeDir != complete["SECONDBOX_GVISOR_RUNTIME_DIR"] ||
		composition.AgentPath != complete["SECONDBOX_GVISOR_AGENT_PATH"] ||
		composition.FlatRootPath != complete["SECONDBOX_GVISOR_FLAT_ROOT_PATH"] ||
		composition.MaterializationPath != complete["SECONDBOX_GVISOR_MATERIALIZATION_PATH"] ||
		composition.MaterializationDigest != complete["SECONDBOX_GVISOR_MATERIALIZATION_DIGEST"] ||
		composition.MaximumVCPUs != 8 || composition.MaximumMemoryBytes != 17179869184 ||
		composition.MaximumDiskBytes != 107374182400 || composition.MaximumInstances != 8 ||
		composition.MaximumOperations != 64 || templateBytes != 8589934592 ||
		composition.NetworkProfile != 0 ||
		composition.NetworkPolicy.CompileOptions.MaximumPins != 17 ||
		composition.NetworkPolicy.CompileOptions.MaximumTTL != 47*time.Second ||
		len(composition.NetworkPolicy.CompileOptions.RunnerAddresses) != 2 ||
		len(composition.NetworkPolicy.CompileOptions.ManagementPrefixes) != 2 ||
		strings.Join(composition.NetworkPolicy.ContextNames(), ",") != "tenant-a,tenant-b" ||
		composition.NetworkPolicy.DNSUpstream.String() != "10.201.0.10:53" ||
		composition.ExecutionImageCacheRoot != complete["SECONDBOX_RUNNER_EXECUTION_IMAGE_CACHE_ROOT"] ||
		composition.ExecutionImageVerificationRoot != complete["SECONDBOX_RUNNER_EXECUTION_IMAGE_VERIFICATION_ROOT"] ||
		composition.ExecutionImageFetcherSocket != complete["SECONDBOX_RUNNER_IMAGE_FETCHER_SOCKET"] {
		t.Fatalf("gVisor composition = %#v templateBytes=%d", composition, templateBytes)
	}
	t.Run("runner memory reserve", func(t *testing.T) {
		t.Setenv("SECONDBOX_GVISOR_RUNNER_MEMORY_RESERVE_BYTES", "")
		composition, _, err := loadGVisorComposition()
		if err != nil || composition.RunnerMemoryReserveBytes != DefaultGVisorRunnerMemoryReserveBytes {
			t.Fatalf("default runner memory reserve = %#v, %v", composition.RunnerMemoryReserveBytes, err)
		}
		t.Setenv("SECONDBOX_GVISOR_RUNNER_MEMORY_RESERVE_BYTES", "1073741824")
		composition, _, err = loadGVisorComposition()
		if err != nil || composition.RunnerMemoryReserveBytes != 1<<30 {
			t.Fatalf("overridden runner memory reserve = %#v, %v", composition.RunnerMemoryReserveBytes, err)
		}
		for _, invalid := range []string{"0", "-1", "512Mi"} {
			t.Setenv("SECONDBOX_GVISOR_RUNNER_MEMORY_RESERVE_BYTES", invalid)
			if _, _, err := loadGVisorComposition(); err == nil {
				t.Fatalf("invalid runner memory reserve %q was accepted", invalid)
			}
		}
	})
	t.Run("network profile", func(t *testing.T) {
		t.Setenv("SECONDBOX_GVISOR_NETWORK_PROFILE", "1")
		composition, _, err := loadGVisorComposition()
		if err != nil || composition.NetworkProfile != 1 {
			t.Fatalf("network profile composition = %#v, %v", composition, err)
		}
		t.Setenv("SECONDBOX_GVISOR_NETWORK_PROFILE", "one")
		if _, _, err := loadGVisorComposition(); err == nil {
			t.Fatal("malformed network profile was accepted")
		}
		t.Setenv("SECONDBOX_GVISOR_NETWORK_PROFILE", "")
		if _, _, err := loadGVisorComposition(); err == nil {
			t.Fatal("an omitted network profile was accepted; sharing profile 0 silently lets reconciliation cross runners")
		}
	})

	for _, required := range []string{
		"SECONDBOX_GVISOR_RUNSC_PATH",
		"SECONDBOX_GVISOR_MATERIALIZATION_DIGEST",
		"SECONDBOX_GVISOR_MAXIMUM_VCPUS",
		"SECONDBOX_RUNNER_NETWORK_POLICY_MAX_DNS_PINS",
		"SECONDBOX_RUNNER_EGRESS_CONTEXT_CONFIG",
		"SECONDBOX_RUNNER_NETWORK_POLICY_DNS_UPSTREAM",
		"SECONDBOX_RUNNER_EXECUTION_IMAGE_CACHE_ROOT",
		"SECONDBOX_RUNNER_EXECUTION_IMAGE_VERIFICATION_ROOT",
		"SECONDBOX_RUNNER_IMAGE_FETCHER_SOCKET",
	} {
		t.Run(required, func(t *testing.T) {
			t.Setenv(required, "")
			if _, _, err := loadGVisorComposition(); err == nil {
				t.Fatalf("missing %s was accepted", required)
			}
		})
	}
	t.Run("relative path rejected", func(t *testing.T) {
		t.Setenv("SECONDBOX_GVISOR_RUNSC_PATH", "bin/runsc")
		if _, _, err := loadGVisorComposition(); err == nil {
			t.Fatal("relative runsc path was accepted")
		}
	})
	t.Run("malformed network policy", func(t *testing.T) {
		t.Setenv("SECONDBOX_RUNNER_NETWORK_POLICY_MAX_DNS_TTL", "forever")
		if _, _, err := loadGVisorComposition(); err == nil {
			t.Fatal("malformed network-policy TTL was accepted")
		}
	})
}

func writeRuntimeContextConfig(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "egress-contexts.json")
	content := `{"schemaVersion":"secondbox.runner-egress-contexts/v1","contexts":[{"name":"tenant-a","gateways":[{"logicalName":"agent-gateway.secondbox.internal","address":"10.210.2.2"}]},{"name":"tenant-b","gateways":[{"logicalName":"agent-gateway.secondbox.internal","address":"10.210.2.3"}]}]}`
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}
