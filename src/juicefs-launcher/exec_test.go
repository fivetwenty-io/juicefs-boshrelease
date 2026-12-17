package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// The exec specs start this test binary again in one of two roles. As the
// launcher, it runs a mount through the runner that a real mount uses, which
// replaces the launcher with JuiceFS. As JuiceFS, it reports the environment
// it sees. The stand-in is a Go program, like JuiceFS, so it reads the first
// copy of a repeated variable, the way JuiceFS does.
const (
	launcherRole = "JUICEFS_LAUNCHER_TEST_LAUNCHER"
	juicefsRole  = "JUICEFS_LAUNCHER_TEST_JUICEFS"
	// stoppedRole runs a mount the way main does, and sends the launcher TERM
	// while it checks the FUSE device, before it replaces itself.
	stoppedRole = "JUICEFS_LAUNCHER_TEST_STOPPED"
)

// reportedVariables are the variables that the stand-in reports.
var reportedVariables = []string{"SSL_CERT_FILE", "SSL_CERT_DIR", "JFS_RSA_PASSPHRASE", "META_PASSWORD"}

func TestMain(m *testing.M) {
	if config := os.Getenv(launcherRole); config != "" {
		os.Exit(launchForTest(config))
	}
	if config := os.Getenv(stoppedRole); config != "" {
		os.Exit(stopBeforeExec(config))
	}
	if os.Getenv(juicefsRole) != "" {
		reportEnvironment()
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// launchForTest runs a mount with the real exec runner, and makes this test
// binary the JuiceFS that the launcher replaces itself with.
func launchForTest(config string) int {
	self, err := os.Executable()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 3
	}
	juicefsBinary = self
	_ = os.Unsetenv(launcherRole)
	_ = os.Setenv(juicefsRole, "1")
	runner, flush := runnerFor("mount", os.Stdout, os.Stderr)
	defer flush()
	err = runWith("mount", config, runner, make(chan os.Signal, 1), func() error { return nil })
	fmt.Fprintln(os.Stderr, "the launcher did not replace itself:", err)
	return 3
}

// stopBeforeExec runs a mount through run, as main does, and sends this
// process TERM before the launcher replaces itself with JuiceFS.
func stopBeforeExec(config string) int {
	self, err := os.Executable()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 3
	}
	juicefsBinary = self
	_ = os.Unsetenv(stoppedRole)
	_ = os.Setenv(juicefsRole, "1")
	fuseCheck = func() error {
		_ = syscall.Kill(os.Getpid(), syscall.SIGTERM)
		time.Sleep(time.Second)
		return nil
	}
	err = run("mount", config)
	fmt.Fprintln(os.Stderr, "the launcher did not replace itself:", err)
	return 3
}

// reportEnvironment prints each reported variable as JuiceFS reads it, and
// how many copies of it the exec passed. It then prints the PID, start time,
// and boot id of this process, which a client record must name.
func reportEnvironment() {
	defer func() {
		stat, _ := os.ReadFile("/proc/self/stat")
		fields := strings.Fields(string(stat[bytes.LastIndexByte(stat, ')')+1:]))
		boot, _ := os.ReadFile("/proc/sys/kernel/random/boot_id")
		fmt.Printf("process %d %s %s\n", os.Getpid(), fields[19], strings.TrimSpace(string(boot)))
	}()
	raw, _ := os.ReadFile("/proc/self/environ")
	for _, key := range reportedVariables {
		copies := 0
		for _, entry := range bytes.Split(raw, []byte{0}) {
			if strings.HasPrefix(string(entry), key+"=") {
				copies++
			}
		}
		value, set := os.LookupEnv(key)
		fmt.Printf("%s set=%t copies=%d value=%s\n", key, set, copies, value)
	}
}

var _ = Describe("The environment that JuiceFS gets from a mount", func() {
	var cfg config
	BeforeEach(func() {
		cfg = config{}
		cfg.Metadata.Type = "postgres"
		cfg.Metadata.Host = "database.internal"
		cfg.Metadata.User = "identity"
		cfg.Metadata.Database = "juicefs"
		cfg.Metadata.Password = "configured-metadata-password"
		cfg.Storage.Type = "s3"
		cfg.Storage.Bucket = "https://objects.internal/bucket"
		cfg.Volume.Name = "volume"
		cfg.Volume.MountPoint = "/mount"
		cfg.Volume.CacheDir = "/cache"
	})
	// mount runs the launcher with variables that its own parent set, and
	// returns what JuiceFS saw for each reported variable.
	mount := func(inherited ...string) map[string]string {
		path := filepath.Join(GinkgoT().TempDir(), "config.json")
		data, err := json.Marshal(cfg)
		Expect(err).NotTo(HaveOccurred())
		Expect(os.WriteFile(path, data, 0600)).To(Succeed())
		launcher := exec.Command(os.Args[0])
		launcher.Env = append(append(os.Environ(), launcherRole+"="+path), inherited...)
		var stderr bytes.Buffer
		launcher.Stderr = &stderr
		output, err := launcher.Output()
		Expect(err).NotTo(HaveOccurred(), stderr.String())
		seen := map[string]string{}
		for _, line := range strings.Split(strings.TrimSpace(string(output)), "\n") {
			key, report, _ := strings.Cut(line, " ")
			seen[key] = report
		}
		Expect(seen).To(HaveLen(len(reportedVariables)+1), string(output))
		return seen
	}
	inherited := []string{"SSL_CERT_FILE=/inherited/ca.crt", "JFS_RSA_PASSPHRASE=inherited-passphrase", "META_PASSWORD=inherited-password"}

	It("trusts the object store CA file and decrypts with the configured passphrase", func() {
		cfg.Storage.CACert = "pem"
		cfg.Storage.CAFile = "/var/vcap/jobs/juicefs-volume-driver/config/storage-ca.crt"
		cfg.Encryption.Passphrase = "configured-passphrase"
		seen := mount(inherited...)
		Expect(seen).To(HaveKeyWithValue("SSL_CERT_FILE", "set=true copies=1 value=/var/vcap/jobs/juicefs-volume-driver/config/storage-ca.crt"))
		Expect(seen).To(HaveKeyWithValue("SSL_CERT_DIR", "set=true copies=1 value=/var/vcap/packages/ca-certificates/no-system-certs"))
		Expect(seen).To(HaveKeyWithValue("JFS_RSA_PASSPHRASE", "set=true copies=1 value=configured-passphrase"))
		Expect(seen).To(HaveKeyWithValue("META_PASSWORD", "set=true copies=1 value=configured-metadata-password"))
	})

	It("trusts the legacy blobstore CA and clears an inherited passphrase when none is configured", func() {
		cfg.Storage.Type, cfg.Storage.Bucket = "", ""
		cfg.Blobstore.Hostname, cfg.Blobstore.Port, cfg.Blobstore.CAFile = "blobstore.internal", "4443", "/var/vcap/jobs/juicefs-volume-driver/config/webdav-ca.crt"
		seen := mount(inherited...)
		Expect(seen).To(HaveKeyWithValue("SSL_CERT_FILE", "set=true copies=1 value=/var/vcap/jobs/juicefs-volume-driver/config/webdav-ca.crt"))
		Expect(seen).To(HaveKeyWithValue("JFS_RSA_PASSPHRASE", "set=true copies=1 value="))
	})

	It("ends at once on a TERM that arrives before it replaces itself with JuiceFS", func() {
		path := filepath.Join(GinkgoT().TempDir(), "config.json")
		data, err := json.Marshal(cfg)
		Expect(err).NotTo(HaveOccurred())
		Expect(os.WriteFile(path, data, 0600)).To(Succeed())
		launcher := exec.Command(os.Args[0])
		launcher.Env = append(os.Environ(), stoppedRole+"="+path)
		output, err := launcher.Output()
		Expect(err).To(HaveOccurred())
		Expect(string(output)).To(BeEmpty(), "JuiceFS must not start")
		status, ok := launcher.ProcessState.Sys().(syscall.WaitStatus)
		Expect(ok).To(BeTrue())
		Expect(status.Signaled()).To(BeTrue(), "the launcher exited with %v instead of ending on TERM", launcher.ProcessState)
		Expect(status.Signal()).To(Equal(syscall.SIGTERM))
	})

	// JuiceFS rewrites its process title, so the driver finds a client that
	// outlived it through this record and not through its command line.
	It("records the PID, start time, and boot id of the process that becomes JuiceFS", func() {
		cfg.Volume.PidFile = filepath.Join(GinkgoT().TempDir(), "mount.pid")
		seen := mount()
		record, err := os.ReadFile(cfg.Volume.PidFile)
		Expect(err).NotTo(HaveOccurred())
		Expect(string(record)).To(Equal(seen["process"] + "\n"))
	})

	It("trusts the release's CA bundle when no CA is configured", func() {
		seen := mount(inherited...)
		Expect(seen).To(HaveKeyWithValue("SSL_CERT_FILE", "set=true copies=1 value=/var/vcap/packages/ca-certificates/certs/ca-certificates.crt"))
	})
})
