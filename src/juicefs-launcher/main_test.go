package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"github.com/cloudfoundry/juicefs-release/src/juicefs-launcher/fakes"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

func TestLauncher(t *testing.T) { RegisterFailHandler(Fail); RunSpecs(t, "JuiceFS Launcher Suite") }

var _ = Describe("Launching JuiceFS", func() {
	var cfg config
	var runner *fakes.FakeRunner
	var path string
	var signals chan os.Signal
	launch := func(mode string, extra ...string) error {
		data, err := json.Marshal(cfg)
		Expect(err).NotTo(HaveOccurred())
		Expect(os.WriteFile(path, data, 0600)).To(Succeed())
		return runWith(mode, path, runner, signals, func() error { return nil }, extra...)
	}
	BeforeEach(func() {
		runner = &fakes.FakeRunner{}
		path = filepath.Join(GinkgoT().TempDir(), "config.json")
		signals = make(chan os.Signal, 1)
		cfg = config{}
		cfg.Metadata.Type = "postgres"
		cfg.Metadata.Host = "database.internal"
		cfg.Metadata.User = "identity"
		cfg.Metadata.Database = "juicefs"
		cfg.Metadata.Password = "db-secret"
		cfg.Storage.Type = "wasb"
		cfg.Storage.Bucket = "https://container.blob.core.windows.net"
		cfg.Storage.AccessKey = "account"
		cfg.Volume.Name = "volume"
		cfg.Volume.MountPoint = "/mount"
		cfg.Volume.CacheDir = "/cache"
	})
	DescribeTable("builds database URLs without exposing passwords", func(kind, options, want string) {
		cfg.Metadata.Type = kind
		cfg.Metadata.Options = options
		uri, err := metadataURL(cfg)
		Expect(err).NotTo(HaveOccurred())
		Expect(uri).To(Equal(want))
		Expect(uri).NotTo(ContainSubstring("db-secret"))
	},
		Entry("postgres", "postgres", "sslmode=disable", "postgres://identity:@database.internal:5432/juicefs?sslmode=disable"), Entry("mysql", "mysql", "parseTime=true", "mysql://identity:@(database.internal:3306)/juicefs?parseTime=true"))
	It("formats without updating existing filesystems and passes secrets in the environment", func() {
		Expect(launch("format")).To(Succeed())
		executable, args, env, ch := runner.RunArgsForCall(0)
		Expect(executable).To(Equal("/var/vcap/packages/juicefs/bin/juicefs"))
		Expect(args).To(Equal([]string{"--no-agent", "format", "--no-update", "--storage", "wasb", "--bucket", cfg.Storage.Bucket, "postgres://identity:@database.internal:5432/juicefs", "volume"}))
		Expect(env).To(ContainElements("META_PASSWORD=db-secret", "ACCESS_KEY=account", "SSL_CERT_FILE=/var/vcap/packages/ca-certificates/certs/ca-certificates.crt"))
		Expect(ch).To(Equal((<-chan os.Signal)(signals)))
	})
	Describe("trash retention and compression", func() {
		const metaURL = "postgres://identity:@database.internal:5432/juicefs"
		days := func(n int) *int { return &n }
		It("formats a new filesystem with them, then converges the retention of an existing one", func() {
			cfg.Volume.TrashDays = days(0)
			cfg.Volume.Compression = "lz4"
			Expect(launch("format")).To(Succeed())
			Expect(runner.RunCallCount()).To(Equal(2))
			executable, args, env, ch := runner.RunArgsForCall(0)
			Expect(executable).To(Equal("/var/vcap/packages/juicefs/bin/juicefs"))
			Expect(args).To(Equal([]string{"--no-agent", "format", "--no-update", "--storage", "wasb", "--bucket", cfg.Storage.Bucket, "--trash-days", "0", "--compress", "lz4", metaURL, "volume"}))
			Expect(ch).To(Equal((<-chan os.Signal)(signals)))
			executable, args, configEnv, ch := runner.RunArgsForCall(1)
			Expect(executable).To(Equal("/var/vcap/packages/juicefs/bin/juicefs"))
			Expect(args).To(Equal([]string{"--no-agent", "config", "--storage", "wasb", "--bucket", cfg.Storage.Bucket, "--trash-days", "0", "--yes", metaURL}))
			Expect(configEnv).To(Equal(env))
			Expect(configEnv).To(ContainElement("META_PASSWORD=db-secret"))
			Expect(ch).To(Equal((<-chan os.Signal)(signals)))
		})
		It("passes a nonzero retention to both commands", func() {
			cfg.Volume.TrashDays = days(7)
			cfg.Volume.Compression = "zstd"
			Expect(launch("format")).To(Succeed())
			_, args, _, _ := runner.RunArgsForCall(0)
			Expect(args).To(ContainElements("--trash-days", "7", "--compress", "zstd"))
			_, args, _, _ = runner.RunArgsForCall(1)
			Expect(args).To(Equal([]string{"--no-agent", "config", "--storage", "wasb", "--bucket", cfg.Storage.Bucket, "--trash-days", "7", "--yes", metaURL}))
		})
		It("changes nothing about either setting when the configuration omits them", func() {
			Expect(launch("format")).To(Succeed())
			Expect(runner.RunCallCount()).To(Equal(2))
			for call := 0; call < 2; call++ {
				_, args, _, _ := runner.RunArgsForCall(call)
				Expect(args).NotTo(ContainElement("--trash-days"))
				Expect(args).NotTo(ContainElement("--compress"))
			}
		})
		It("reads both settings from the rendered configuration", func() {
			Expect(os.WriteFile(path, []byte(`{"metadata":{"type":"postgres","host":"database.internal","user":"identity","database":"juicefs"},"storage":{"type":"wasb","bucket":"https://container.blob.core.windows.net","access_key":"account"},"volume":{"name":"volume","trashDays":3,"compression":"none"}}`), 0600)).To(Succeed())
			Expect(runWith("format", path, runner, signals, nil)).To(Succeed())
			_, args, _, _ := runner.RunArgsForCall(0)
			Expect(args).To(ContainElements("--trash-days", "3", "--compress", "none"))
		})
		It("leaves them out of mounts and quotas", func() {
			cfg.Volume.TrashDays = days(0)
			cfg.Volume.Compression = "lz4"
			Expect(launch("mount")).To(Succeed())
			Expect(launch("quota", "/cf-volumes/instance", "2", "100")).To(Succeed())
			Expect(runner.RunCallCount()).To(Equal(2))
			for call := 0; call < 2; call++ {
				_, args, _, _ := runner.RunArgsForCall(call)
				Expect(args).NotTo(ContainElements("--trash-days", "--compress", "config"))
			}
		})
		DescribeTable("rejects settings JuiceFS or this release cannot honor before running anything", func(retention *int, compression string) {
			cfg.Volume.TrashDays = retention
			cfg.Volume.Compression = compression
			Expect(launch("format")).To(MatchError(MatchRegexp("invalid (trash days|compression)")))
			Expect(runner.RunCallCount()).To(BeZero())
		},
			Entry("negative retention", days(-1), "lz4"),
			Entry("retention above 36500 days", days(36501), "lz4"),
			Entry("unknown compression", days(0), "gzip"),
			Entry("compression in the wrong case", days(0), "LZ4"),
		)
		It("accepts the largest retention", func() {
			cfg.Volume.TrashDays = days(36500)
			Expect(launch("format")).To(Succeed())
		})
		It("does not converge the retention when the format fails", func() {
			cfg.Volume.TrashDays = days(0)
			runner.RunReturnsOnCall(0, errors.New("backend unavailable"))
			Expect(launch("format")).To(MatchError("backend unavailable"))
			Expect(runner.RunCallCount()).To(Equal(1))
		})
		It("names the config command when it fails", func() {
			cfg.Volume.TrashDays = days(0)
			runner.RunReturnsOnCall(1, errors.New("exit status 1"))
			Expect(launch("format")).To(MatchError("juicefs config: exit status 1"))
		})
		It("does not start the config command after a stop signal", func() {
			cfg.Volume.TrashDays = days(0)
			runner.RunStub = func(string, []string, []string, <-chan os.Signal) error {
				signals <- syscall.SIGTERM
				return nil
			}
			Expect(launch("format")).To(MatchError("stopped by terminated before juicefs config"))
			Expect(runner.RunCallCount()).To(Equal(1))
		})
	})
	Describe("object store of an existing filesystem", func() {
		const metaURL = "postgres://identity:@database.internal:5432/juicefs"
		It("points the filesystem at the configured storage and bucket on every format run", func() {
			cfg.Storage.Type = "s3"
			cfg.Storage.Bucket = "https://objects.example.com/juicefs"
			cfg.Storage.SecretKey = "object-secret"
			Expect(launch("format")).To(Succeed())
			Expect(runner.RunCallCount()).To(Equal(2))
			_, args, env, _ := runner.RunArgsForCall(1)
			Expect(args).To(Equal([]string{"--no-agent", "config", "--storage", "s3", "--bucket", "https://objects.example.com/juicefs", "--yes", metaURL}))
			Expect(env).To(ContainElements("ACCESS_KEY=account", "SECRET_KEY=object-secret"))
			Expect(strings.Join(args, " ")).NotTo(ContainSubstring("account"))
			Expect(strings.Join(args, " ")).NotTo(ContainSubstring("object-secret"))
		})
		It("converges the legacy WebDAV endpoint", func() {
			cfg.Storage.Type, cfg.Storage.Bucket = "", ""
			cfg.Blobstore.Hostname, cfg.Blobstore.Port = "blob", "4443"
			Expect(launch("format")).To(Succeed())
			_, args, _, _ := runner.RunArgsForCall(1)
			Expect(args).To(Equal([]string{"--no-agent", "config", "--storage", "webdav", "--bucket", "https://blob:4443/admin/", "--yes", metaURL}))
		})
		It("leaves the object store out of mounts, quotas, and operator commands", func() {
			Expect(launch("mount")).To(Succeed())
			Expect(launch("quota", "/cf-volumes/instance", "2", "100")).To(Succeed())
			Expect(launch("admin", "config")).To(Succeed())
			for call := 0; call < 3; call++ {
				_, args, _, _ := runner.RunArgsForCall(call)
				Expect(args).NotTo(ContainElement("--bucket"))
			}
		})
	})
	Describe("metadata dump", func() {
		const metaURL = "postgres://identity:@database.internal:5432/juicefs"
		var out string
		BeforeEach(func() {
			out = filepath.Join(GinkgoT().TempDir(), "meta.json")
			cfg.Storage.SecretKey = "object-secret"
			cfg.Encryption.Passphrase = "rsa-passphrase"
		})
		It("dumps the metadata with the secrets only in the environment", func() {
			Expect(launch("admin", "dump", out)).To(Succeed())
			Expect(runner.RunCallCount()).To(Equal(1))
			executable, args, env, ch := runner.RunArgsForCall(0)
			Expect(executable).To(Equal("/var/vcap/packages/juicefs/bin/juicefs"))
			Expect(args).To(Equal([]string{"--no-agent", "dump", metaURL, out}))
			Expect(env).To(ContainElements("META_PASSWORD=db-secret", "SECRET_KEY=object-secret", "JFS_RSA_PASSPHRASE=rsa-passphrase"))
			Expect(strings.Join(args, " ")).NotTo(ContainSubstring("db-secret"))
			Expect(strings.Join(args, " ")).NotTo(ContainSubstring("object-secret"))
			Expect(ch).To(Equal((<-chan os.Signal)(signals)))
		})
		It("never asks JuiceFS to keep the secret keys", func() {
			Expect(launch("admin", "dump", out)).To(Succeed())
			_, args, _, _ := runner.RunArgsForCall(0)
			Expect(args).NotTo(ContainElement(ContainSubstring("keep-secret-key")))
		})
		It("has the output files private before JuiceFS writes to them", func() {
			var modes []os.FileMode
			runner.RunStub = func(string, []string, []string, <-chan os.Signal) error {
				for _, name := range []string{out, out + ".tmp"} {
					info, err := os.Stat(name)
					Expect(err).NotTo(HaveOccurred())
					modes = append(modes, info.Mode().Perm())
				}
				return nil
			}
			Expect(launch("admin", "dump", out)).To(Succeed())
			Expect(modes).To(Equal([]os.FileMode{0600, 0600}))
		})
		It("makes a loose leftover temporary file private", func() {
			Expect(os.WriteFile(out+".tmp", []byte("old"), 0644)).To(Succeed())
			Expect(launch("admin", "dump", out)).To(Succeed())
			info, err := os.Stat(out + ".tmp")
			Expect(err).NotTo(HaveOccurred())
			Expect(info.Mode().Perm()).To(Equal(os.FileMode(0600)))
		})
		It("refuses to overwrite an existing file", func() {
			Expect(os.WriteFile(out, []byte("keep me"), 0600)).To(Succeed())
			Expect(launch("admin", "dump", out)).To(MatchError(ContainSubstring("already exists")))
			Expect(runner.RunCallCount()).To(BeZero())
			kept, err := os.ReadFile(out)
			Expect(err).NotTo(HaveOccurred())
			Expect(string(kept)).To(Equal("keep me"))
		})
		It("removes the files it created when the dump fails", func() {
			runner.RunReturns(errors.New("exit status 1"))
			Expect(launch("admin", "dump", out)).To(MatchError("exit status 1"))
			Expect(out).NotTo(BeAnExistingFile())
			Expect(out + ".tmp").NotTo(BeAnExistingFile())
		})
		It("requires one absolute output path and never writes to standard output", func() {
			Expect(launch("admin", "dump")).To(MatchError(ContainSubstring("admin dump requires one output file path")))
			Expect(launch("admin", "dump", "-")).To(MatchError(ContainSubstring("admin dump requires one output file path")))
			Expect(launch("admin", "dump", "")).To(MatchError(ContainSubstring("admin dump requires one output file path")))
			Expect(launch("admin", "dump", "relative.json")).To(MatchError(ContainSubstring("must be an absolute path")))
			Expect(launch("admin", "dump", out, "--keep-secret-key")).To(MatchError(ContainSubstring("admin dump requires one output file path")))
			Expect(runner.RunCallCount()).To(BeZero())
		})
		It("does not need the volume to be mounted", func() {
			Expect(launch("admin", "dump", out)).To(Succeed())
			_, args, _, _ := runner.RunArgsForCall(0)
			Expect(args).NotTo(ContainElement(cfg.Volume.MountPoint))
		})
	})
	Describe("object store key rotation", func() {
		const metaURL = "postgres://identity:@database.internal:5432/juicefs"
		BeforeEach(func() {
			cfg.Storage.Type = "s3"
			cfg.Storage.Bucket = "https://objects.example.com/juicefs"
			cfg.Storage.AccessKey = "new-account"
			cfg.Storage.SecretKey = "new-secret"
			cfg.Storage.SessionToken = "new-token"
			cfg.Encryption.Passphrase = "rsa-passphrase"
		})
		It("applies the configured keys, storage, and bucket in one config command", func() {
			Expect(launch("admin", "rotate-keys")).To(Succeed())
			Expect(runner.RunCallCount()).To(Equal(1))
			executable, args, env, ch := runner.RunArgsForCall(0)
			Expect(executable).To(Equal("/var/vcap/packages/juicefs/bin/juicefs"))
			Expect(args).To(Equal([]string{"--no-agent", "config", "--storage", "s3", "--bucket", "https://objects.example.com/juicefs", "--access-key", "new-account", "--secret-key", "new-secret", "--session-token", "new-token", metaURL}))
			Expect(env).To(ContainElements("META_PASSWORD=db-secret", "JFS_RSA_PASSPHRASE=rsa-passphrase"))
			Expect(ch).To(Equal((<-chan os.Signal)(signals)))
		})
		It("never passes --force, so JuiceFS tests the keys before it saves them", func() {
			Expect(launch("admin", "rotate-keys")).To(Succeed())
			_, args, _, _ := runner.RunArgsForCall(0)
			Expect(args).NotTo(ContainElement("--force"))
		})
		It("clears a session token that the configuration no longer has", func() {
			cfg.Storage.SessionToken = ""
			Expect(launch("admin", "rotate-keys")).To(Succeed())
			_, args, _, _ := runner.RunArgsForCall(0)
			i := slices.Index(args, "--session-token")
			Expect(i).To(BeNumerically(">=", 0))
			Expect(args[i+1]).To(BeEmpty())
		})
		It("rotates the legacy WebDAV credentials", func() {
			cfg.Storage = config{}.Storage
			cfg.Blobstore.Hostname, cfg.Blobstore.Port = "blob", "4443"
			cfg.Blobstore.User, cfg.Blobstore.Password = "juicefs", "blob-secret"
			Expect(launch("admin", "rotate-keys")).To(Succeed())
			_, args, _, _ := runner.RunArgsForCall(0)
			Expect(args).To(Equal([]string{"--no-agent", "config", "--storage", "webdav", "--bucket", "https://blob:4443/admin/", "--access-key", "juicefs", "--secret-key", "blob-secret", "--session-token", "", metaURL}))
		})
		It("builds the same command on every run, so a repeat or an unchanged key is safe", func() {
			Expect(launch("admin", "rotate-keys")).To(Succeed())
			Expect(launch("admin", "rotate-keys")).To(Succeed())
			Expect(runner.RunCallCount()).To(Equal(2))
			_, first, _, _ := runner.RunArgsForCall(0)
			_, second, _, _ := runner.RunArgsForCall(1)
			Expect(second).To(Equal(first))
		})
		It("reports that the filesystem keeps its current keys when JuiceFS rejects the new ones", func() {
			runner.RunReturns(errors.New("exit status 1"))
			err := launch("admin", "rotate-keys")
			Expect(err).To(MatchError("rotate-keys failed, so the filesystem keeps its current object store keys: juicefs config: exit status 1"))
			Expect(err.Error()).NotTo(ContainSubstring("new-secret"))
			Expect(err.Error()).NotTo(ContainSubstring("new-account"))
		})
		It("refuses arguments before running anything", func() {
			Expect(launch("admin", "rotate-keys", "--force")).To(MatchError(ContainSubstring("admin rotate-keys takes no arguments")))
			Expect(launch("admin", "rotate-keys", "--secret-key", "typed")).To(HaveOccurred())
			Expect(runner.RunCallCount()).To(BeZero())
		})
		It("keeps the keys off the command line of format, mount, and the other operator commands", func() {
			Expect(launch("format")).To(Succeed())
			Expect(launch("mount")).To(Succeed())
			Expect(launch("admin", "config")).To(Succeed())
			Expect(launch("admin", "status")).To(Succeed())
			Expect(launch("admin", "gc")).To(Succeed())
			for call := 0; call < runner.RunCallCount(); call++ {
				_, args, _, _ := runner.RunArgsForCall(call)
				joined := strings.Join(args, " ")
				Expect(joined).NotTo(ContainSubstring("new-account"))
				Expect(joined).NotTo(ContainSubstring("new-secret"))
				Expect(joined).NotTo(ContainSubstring("new-token"))
				Expect(args).NotTo(ContainElements("--access-key", "--secret-key", "--session-token"))
			}
		})
	})
	Describe("block size and hash prefix", func() {
		const metaURL = "postgres://identity:@database.internal:5432/juicefs"
		size := func(n int) *int { return &n }
		flag := func(b bool) *bool { return &b }
		It("formats a new filesystem with them and leaves them out of every other run", func() {
			cfg.Volume.BlockSizeKiB = size(1024)
			cfg.Volume.HashPrefix = flag(true)
			runner.OutputReturns([]byte(`{"BlockSize":1024,"HashPrefix":true}`), nil)
			Expect(launch("format")).To(Succeed())
			Expect(runner.RunCallCount()).To(Equal(2))
			_, args, _, _ := runner.RunArgsForCall(0)
			Expect(args).To(Equal([]string{"--no-agent", "format", "--no-update", "--storage", "wasb", "--bucket", cfg.Storage.Bucket, "--block-size", "1024", "--hash-prefix", metaURL, "volume"}))
			Expect(launch("mount")).To(Succeed())
			Expect(launch("quota", "/cf-volumes/instance", "2", "100")).To(Succeed())
			Expect(launch("admin", "config")).To(Succeed())
			for call := 1; call < 5; call++ {
				_, args, _, _ := runner.RunArgsForCall(call)
				Expect(args).NotTo(ContainElement("--block-size"))
				Expect(args).NotTo(ContainElement("--hash-prefix"))
			}
		})
		It("leaves the hash prefix off when it is false or omitted", func() {
			cfg.Volume.HashPrefix = flag(false)
			runner.OutputReturns([]byte(`{"BlockSize":4096}`), nil)
			Expect(launch("format")).To(Succeed())
			cfg.Volume.HashPrefix = nil
			Expect(launch("format")).To(Succeed())
			for call := 0; call < 2; call++ {
				_, args, _, _ := runner.RunArgsForCall(call)
				Expect(args).NotTo(ContainElement("--hash-prefix"))
				Expect(args).NotTo(ContainElement("--block-size"))
			}
		})
		It("reads both settings from the rendered configuration", func() {
			Expect(os.WriteFile(path, []byte(`{"metadata":{"type":"postgres","host":"database.internal","user":"identity","database":"juicefs"},"storage":{"type":"wasb","bucket":"https://container.blob.core.windows.net","access_key":"account"},"volume":{"name":"volume","blockSizeKiB":64,"hashPrefix":true}}`), 0600)).To(Succeed())
			runner.OutputReturns([]byte(`{"BlockSize":64,"HashPrefix":true}`), nil)
			Expect(runWith("format", path, runner, signals, nil)).To(Succeed())
			_, args, _, _ := runner.RunArgsForCall(0)
			Expect(args).To(ContainElements("--block-size", "64", "--hash-prefix"))
		})
		DescribeTable("accepts only the block sizes JuiceFS uses without rounding", func(kib int, valid bool) {
			cfg.Volume.BlockSizeKiB = size(kib)
			runner.OutputReturns([]byte(`{"BlockSize":4096}`), nil)
			err := launch("format")
			if valid {
				Expect(err).NotTo(HaveOccurred())
				_, args, _, _ := runner.RunArgsForCall(0)
				Expect(args).To(ContainElements("--block-size", strconv.Itoa(kib)))
				return
			}
			Expect(err).To(MatchError(fmt.Sprintf("invalid block size %d KiB: want a power of two from 64 to 16384", kib)))
			Expect(runner.RunCallCount()).To(BeZero())
		},
			Entry("smallest", 64, true),
			Entry("JuiceFS default", 4096, true),
			Entry("largest", 16384, true),
			Entry("zero", 0, false),
			Entry("negative", -4096, false),
			Entry("below the smallest", 32, false),
			Entry("not a power of two", 1000, false),
			Entry("above the largest", 32768, false),
		)
	})
	Describe("capacity and inode quotas", func() {
		const metaURL = "postgres://identity:@database.internal:5432/juicefs"
		quota := func(n int64) *int64 { return &n }
		It("formats a new filesystem with them, then converges an existing one", func() {
			cfg.Volume.CapacityGiB = quota(100)
			cfg.Volume.Inodes = quota(1000000)
			Expect(launch("format")).To(Succeed())
			Expect(runner.RunCallCount()).To(Equal(2))
			_, args, _, _ := runner.RunArgsForCall(0)
			Expect(args).To(Equal([]string{"--no-agent", "format", "--no-update", "--storage", "wasb", "--bucket", cfg.Storage.Bucket, "--capacity", "100", "--inodes", "1000000", metaURL, "volume"}))
			_, args, _, _ = runner.RunArgsForCall(1)
			Expect(args).To(Equal([]string{"--no-agent", "config", "--storage", "wasb", "--bucket", cfg.Storage.Bucket, "--capacity", "100", "--inodes", "1000000", "--yes", metaURL}))
		})
		It("removes a quota that is set to zero", func() {
			cfg.Volume.TrashDays = new(int)
			cfg.Volume.CapacityGiB = quota(0)
			cfg.Volume.Inodes = quota(0)
			Expect(launch("format")).To(Succeed())
			_, args, _, _ := runner.RunArgsForCall(1)
			Expect(args).To(Equal([]string{"--no-agent", "config", "--storage", "wasb", "--bucket", cfg.Storage.Bucket, "--trash-days", "0", "--capacity", "0", "--inodes", "0", "--yes", metaURL}))
		})
		It("leaves the quotas of an existing filesystem alone when the configuration omits them", func() {
			Expect(launch("format")).To(Succeed())
			for call := 0; call < runner.RunCallCount(); call++ {
				_, args, _, _ := runner.RunArgsForCall(call)
				Expect(args).NotTo(ContainElement("--capacity"))
				Expect(args).NotTo(ContainElement("--inodes"))
			}
		})
		It("reads both quotas from the rendered configuration and leaves them out of mounts", func() {
			Expect(os.WriteFile(path, []byte(`{"metadata":{"type":"postgres","host":"database.internal","user":"identity","database":"juicefs"},"storage":{"type":"wasb","bucket":"https://container.blob.core.windows.net","access_key":"account"},"volume":{"name":"volume","mountPoint":"/mount","capacityGiB":5,"inodes":7}}`), 0600)).To(Succeed())
			Expect(runWith("format", path, runner, signals, nil)).To(Succeed())
			_, args, _, _ := runner.RunArgsForCall(1)
			Expect(args).To(ContainElements("--capacity", "5", "--inodes", "7"))
			Expect(runWith("mount", path, runner, signals, func() error { return nil })).To(Succeed())
			_, args, _, _ = runner.RunArgsForCall(2)
			Expect(args).NotTo(ContainElement("--capacity"))
			Expect(args).NotTo(ContainElement("--inodes"))
		})
		DescribeTable("rejects quotas JuiceFS cannot store before running anything", func(capacity, inodes *int64, message string) {
			cfg.Volume.CapacityGiB = capacity
			cfg.Volume.Inodes = inodes
			Expect(launch("format")).To(MatchError(message))
			Expect(runner.RunCallCount()).To(BeZero())
		},
			Entry("negative capacity", quota(-1), nil, "invalid capacity -1 GiB: want 0 to 8589934591"),
			Entry("capacity whose size in bytes overflows", quota(8589934592), nil, "invalid capacity 8589934592 GiB: want 0 to 8589934591"),
			Entry("negative inodes", nil, quota(-1), "invalid inodes -1: want 0 or more"),
		)
		It("accepts the largest capacity", func() {
			cfg.Volume.CapacityGiB = quota(8589934591)
			Expect(launch("format")).To(Succeed())
		})
	})
	Describe("object store access key in JuiceFS output", func() {
		// juicefs format logs the settings of a new filesystem with the secret
		// key masked and the access key in the clear.
		const formatted = "2026/12/16 10:00:00.000000 juicefs[1] <INFO>: Volume is formatted as {\n  \"Name\": \"volume\",\n  \"AccessKey\": \"account-\\\"key\",\n  \"SecretKey\": \"removed\",\n  \"BlockSize\": 4096\n} [format.go:608]\n"
		const redacted = "2026/12/16 10:00:00.000000 juicefs[1] <INFO>: Volume is formatted as {\n  \"Name\": \"volume\",\n  \"AccessKey\": \"removed\",\n  \"SecretKey\": \"removed\",\n  \"BlockSize\": 4096\n} [format.go:608]\n"
		It("masks the access key and leaves every other line alone", func() {
			var out bytes.Buffer
			w := newRedactingWriter(&out)
			_, err := w.Write([]byte(formatted))
			Expect(err).NotTo(HaveOccurred())
			Expect(w.Close()).To(Succeed())
			Expect(out.String()).To(Equal(redacted))
		})
		It("masks a key that arrives across several writes, and flushes a last line without a newline", func() {
			var out bytes.Buffer
			w := newRedactingWriter(&out)
			for _, b := range []byte(strings.TrimSuffix(formatted, "\n")) {
				_, err := w.Write([]byte{b})
				Expect(err).NotTo(HaveOccurred())
			}
			Expect(out.String()).NotTo(ContainSubstring("account"))
			Expect(w.Close()).To(Succeed())
			Expect(out.String()).To(Equal(strings.TrimSuffix(redacted, "\n")))
		})
		It("masks the old and new access keys in the changes juicefs config reports", func() {
			// juicefs config prints each changed setting after it saves it,
			// with the access key in the clear and the secrets as "updated".
			var out bytes.Buffer
			w := newRedactingWriter(&out)
			_, err := w.Write([]byte("   storage: webdav -> s3\naccess-key: old-account -> new-account\nsecret-key: updated\nsession-token: updated\n"))
			Expect(err).NotTo(HaveOccurred())
			Expect(w.Close()).To(Succeed())
			Expect(out.String()).To(Equal("   storage: webdav -> s3\naccess-key: removed -> removed\nsecret-key: updated\nsession-token: updated\n"))
		})
		It("masks the output of juicefs format and admin commands, and passes mounts through untouched", func() {
			var stdout, stderr bytes.Buffer
			script := []string{"-c", `printf '  "AccessKey": "account",\n'; printf '  "AccessKey": "account"\n' >&2`}
			for _, mode := range []string{"format", "admin"} {
				stdout.Reset()
				stderr.Reset()
				runner, done := runnerFor(mode, &stdout, &stderr)
				Expect(runner.Run("/bin/sh", script, os.Environ(), nil)).To(Succeed())
				done()
				Expect(stdout.String()).To(Equal("  \"AccessKey\": \"removed\",\n"), mode)
				Expect(stderr.String()).To(Equal("  \"AccessKey\": \"removed\"\n"), mode)
			}
			for _, mode := range []string{"mount", "quota"} {
				runner, done := runnerFor(mode, &stdout, &stderr)
				Expect(runner.Stdout).To(BeNil(), mode)
				Expect(runner.Stderr).To(BeNil(), mode)
				done()
			}
		})
		It("replaces the launcher with the JuiceFS client for a mount and runs every other mode as a child", func() {
			for mode, replace := range map[string]bool{"mount": true, "format": false, "quota": false, "admin": false} {
				runner, done := runnerFor(mode, &bytes.Buffer{}, &bytes.Buffer{})
				Expect(runner.Exec).To(Equal(replace), mode)
				done()
			}
		})
	})
	Describe("encryption at rest", func() {
		const metaURL = "postgres://identity:@database.internal:5432/juicefs"
		const passphrase = "rsa-passphrase"
		var logs *bytes.Buffer
		BeforeEach(func() {
			logs = &bytes.Buffer{}
			log.SetOutput(logs)
			DeferCleanup(func() { log.SetOutput(os.Stderr) })
			cfg.Encryption.RSAKeyFile = "/var/vcap/jobs/juicefs-volume/config/encryption-rsa-key.pem"
			cfg.Encryption.Algo = "chacha20-rsa"
			cfg.Encryption.Passphrase = passphrase
			runner.OutputReturns([]byte(`{"Name":"volume","EncryptKey":"removed","EncryptAlgo":"chacha20-rsa"}`), nil)
		})
		It("formats a new filesystem with the key file and algorithm, and never the key or passphrase", func() {
			Expect(launch("format")).To(Succeed())
			_, args, _, _ := runner.RunArgsForCall(0)
			Expect(args).To(Equal([]string{"--no-agent", "format", "--no-update", "--storage", "wasb", "--bucket", cfg.Storage.Bucket, "--encrypt-rsa-key", cfg.Encryption.RSAKeyFile, "--encrypt-algo", "chacha20-rsa", metaURL, "volume"}))
			_, args, _, _ = runner.RunArgsForCall(1)
			Expect(args).NotTo(ContainElement("--encrypt-rsa-key"))
			Expect(args).NotTo(ContainElement("--encrypt-algo"))
			Expect(logs.String()).To(BeEmpty())
		})
		It("leaves the algorithm to JuiceFS when only the key is configured", func() {
			cfg.Encryption.Algo = ""
			runner.OutputReturns([]byte(`{"Name":"volume","EncryptKey":"removed","EncryptAlgo":"aes256gcm-rsa"}`), nil)
			Expect(launch("format")).To(Succeed())
			_, args, _, _ := runner.RunArgsForCall(0)
			Expect(args).To(ContainElements("--encrypt-rsa-key", cfg.Encryption.RSAKeyFile))
			Expect(args).NotTo(ContainElement("--encrypt-algo"))
			Expect(logs.String()).To(BeEmpty())
		})
		It("gives the passphrase to every juicefs run through the environment only", func() {
			Expect(launch("format")).To(Succeed())
			Expect(launch("mount")).To(Succeed())
			Expect(launch("quota", "/cf-volumes/instance", "2", "100")).To(Succeed())
			Expect(launch("admin", "gc")).To(Succeed())
			Expect(runner.RunCallCount()).To(Equal(5))
			for call := 0; call < runner.RunCallCount(); call++ {
				_, args, env, _ := runner.RunArgsForCall(call)
				Expect(env).To(ContainElement("JFS_RSA_PASSPHRASE=" + passphrase))
				Expect(strings.Join(args, " ")).NotTo(ContainSubstring(passphrase))
			}
			_, args, env, _ := runner.OutputArgsForCall(0)
			Expect(env).To(ContainElement("JFS_RSA_PASSPHRASE=" + passphrase))
			Expect(strings.Join(args, " ")).NotTo(ContainSubstring(passphrase))
			Expect(logs.String()).NotTo(ContainSubstring(passphrase))
		})
		It("clears an inherited passphrase when none is configured", func() {
			GinkgoT().Setenv("JFS_RSA_PASSPHRASE", "inherited")
			cfg.Encryption.RSAKeyFile, cfg.Encryption.Algo, cfg.Encryption.Passphrase = "", "", ""
			Expect(launch("mount")).To(Succeed())
			// exec keeps the last value of a repeated variable.
			_, _, env, _ := runner.RunArgsForCall(0)
			last := ""
			for _, variable := range env {
				if strings.HasPrefix(variable, "JFS_RSA_PASSPHRASE=") {
					last = variable
				}
			}
			Expect(last).To(Equal("JFS_RSA_PASSPHRASE="))
		})
		It("reads the encryption settings from the rendered configuration", func() {
			Expect(os.WriteFile(path, []byte(`{"metadata":{"type":"postgres","host":"database.internal","user":"identity","database":"juicefs"},"storage":{"type":"wasb","bucket":"https://container.blob.core.windows.net","access_key":"account"},"encryption":{"rsaKeyFile":"/key.pem","algo":"aes256gcm-rsa","passphrase":"from-file"},"volume":{"name":"volume","mountPoint":"/mount"}}`), 0600)).To(Succeed())
			runner.OutputReturns([]byte(`{"EncryptKey":"removed","EncryptAlgo":"aes256gcm-rsa"}`), nil)
			Expect(runWith("format", path, runner, signals, nil)).To(Succeed())
			_, args, env, _ := runner.RunArgsForCall(0)
			Expect(args).To(ContainElements("--encrypt-rsa-key", "/key.pem", "--encrypt-algo", "aes256gcm-rsa"))
			Expect(env).To(ContainElement("JFS_RSA_PASSPHRASE=from-file"))
		})
		It("logs one line when an existing filesystem is not encrypted", func() {
			runner.OutputReturns([]byte(`{"Name":"volume","EncryptAlgo":"aes256gcm-rsa"}`), nil)
			Expect(launch("format")).To(Succeed())
			Expect(logs.String()).To(ContainSubstring(`configured encryption "chacha20-rsa" differs from the existing filesystem's encryption "none"; the filesystem keeps "none" because JuiceFS cannot change encryption after format`))
			Expect(strings.Count(logs.String(), "\n")).To(Equal(1))
		})
		It("logs one line when an existing filesystem uses another algorithm", func() {
			runner.OutputReturns([]byte(`{"Name":"volume","EncryptKey":"removed","EncryptAlgo":"aes256gcm-rsa"}`), nil)
			Expect(launch("format")).To(Succeed())
			Expect(logs.String()).To(ContainSubstring(`configured encryption "chacha20-rsa" differs from the existing filesystem's encryption "aes256gcm-rsa"`))
		})
		It("does not compare encryption when no key is configured", func() {
			cfg.Encryption.RSAKeyFile, cfg.Encryption.Algo = "", ""
			Expect(launch("format")).To(Succeed())
			Expect(runner.OutputCallCount()).To(BeZero())
		})
		DescribeTable("rejects settings JuiceFS cannot use before running anything", func(keyFile, algo, message string) {
			cfg.Encryption.RSAKeyFile, cfg.Encryption.Algo = keyFile, algo
			err := launch("format")
			Expect(err).To(MatchError(message))
			Expect(err.Error()).NotTo(ContainSubstring(passphrase))
			Expect(runner.RunCallCount()).To(BeZero())
		},
			Entry("unknown algorithm", "/key.pem", "aes128", `invalid encryption algorithm "aes128": want aes256gcm-rsa or chacha20-rsa`),
			Entry("algorithm without a key", "", "aes256gcm-rsa", `encryption algorithm "aes256gcm-rsa" needs an RSA key file`),
		)
	})
	Describe("bandwidth limits", func() {
		const metaURL = "postgres://identity:@database.internal:5432/juicefs"
		limit := func(n int64) *int64 { return &n }
		It("converges them with config only, because format has no such options", func() {
			cfg.Volume.UploadLimitMbps = limit(100)
			cfg.Volume.DownloadLimitMbps = limit(0)
			Expect(launch("format")).To(Succeed())
			Expect(runner.RunCallCount()).To(Equal(2))
			_, args, _, _ := runner.RunArgsForCall(0)
			Expect(args).NotTo(ContainElement("--upload-limit"))
			Expect(args).NotTo(ContainElement("--download-limit"))
			_, args, _, _ = runner.RunArgsForCall(1)
			Expect(args).To(Equal([]string{"--no-agent", "config", "--storage", "wasb", "--bucket", cfg.Storage.Bucket, "--upload-limit", "100", "--download-limit", "0", "--yes", metaURL}))
		})
		It("leaves the limits of an existing filesystem alone when the configuration omits them", func() {
			Expect(launch("format")).To(Succeed())
			for call := 0; call < runner.RunCallCount(); call++ {
				_, args, _, _ := runner.RunArgsForCall(call)
				Expect(args).NotTo(ContainElement("--upload-limit"))
				Expect(args).NotTo(ContainElement("--download-limit"))
			}
		})
		It("reads both limits from the rendered configuration and leaves them out of mounts", func() {
			Expect(os.WriteFile(path, []byte(`{"metadata":{"type":"postgres","host":"database.internal","user":"identity","database":"juicefs"},"storage":{"type":"wasb","bucket":"https://container.blob.core.windows.net","access_key":"account"},"volume":{"name":"volume","mountPoint":"/mount","uploadLimitMbps":8,"downloadLimitMbps":9}}`), 0600)).To(Succeed())
			Expect(runWith("format", path, runner, signals, nil)).To(Succeed())
			_, args, _, _ := runner.RunArgsForCall(1)
			Expect(args).To(ContainElements("--upload-limit", "8", "--download-limit", "9"))
			Expect(runWith("mount", path, runner, signals, func() error { return nil })).To(Succeed())
			_, args, _, _ = runner.RunArgsForCall(2)
			Expect(args).NotTo(ContainElement("--upload-limit"))
			Expect(args).NotTo(ContainElement("--download-limit"))
		})
		DescribeTable("rejects negative limits before running anything", func(upload, download *int64, message string) {
			cfg.Volume.UploadLimitMbps = upload
			cfg.Volume.DownloadLimitMbps = download
			Expect(launch("format")).To(MatchError(message))
			Expect(runner.RunCallCount()).To(BeZero())
		},
			Entry("upload", limit(-1), nil, "invalid upload limit -1 Mbps: want 0 or more"),
			Entry("download", nil, limit(-1), "invalid download limit -1 Mbps: want 0 or more"),
		)
	})
	Describe("client record", func() {
		It("records this process before it runs JuiceFS, because JuiceFS takes over its PID", func() {
			cfg.Volume.PidFile = filepath.Join(GinkgoT().TempDir(), "mount.pid")
			runner.RunStub = func(string, []string, []string, <-chan os.Signal) error {
				record, err := os.ReadFile(cfg.Volume.PidFile)
				Expect(err).NotTo(HaveOccurred())
				fields := strings.Fields(string(record))
				Expect(fields).To(HaveLen(3))
				Expect(fields[0]).To(Equal(strconv.Itoa(os.Getpid())))
				stat, err := os.ReadFile("/proc/self/stat")
				Expect(err).NotTo(HaveOccurred())
				Expect(fields[1]).To(Equal(strings.Fields(string(stat[bytes.LastIndexByte(stat, ')')+1:]))[19]))
				boot, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
				Expect(err).NotTo(HaveOccurred())
				Expect(fields[2]).To(Equal(strings.TrimSpace(string(boot))))
				return nil
			}
			Expect(launch("mount")).To(Succeed())
			Expect(runner.RunCallCount()).To(Equal(1))
		})
		It("does not mount a client that it cannot record", func() {
			cfg.Volume.PidFile = filepath.Join(GinkgoT().TempDir(), "missing", "mount.pid")
			Expect(launch("mount")).To(MatchError(ContainSubstring("record the JuiceFS client")))
			Expect(runner.RunCallCount()).To(BeZero())
		})
		It("records nothing for other modes", func() {
			cfg.Volume.PidFile = filepath.Join(GinkgoT().TempDir(), "mount.pid")
			Expect(launch("format")).To(Succeed())
			Expect(launch("quota", "/cf-volumes/instance", "2", "100")).To(Succeed())
			Expect(cfg.Volume.PidFile).NotTo(BeAnExistingFile())
		})
	})
	Describe("background jobs", func() {
		It("turns them off for a mount that does not own them", func() {
			cfg.Volume.CacheSizeMiB = 1024
			Expect(launch("mount")).To(Succeed())
			_, args, _, _ := runner.RunArgsForCall(0)
			Expect(args).NotTo(ContainElement("--no-bgjob"))
			cfg.Volume.NoBGJob = true
			Expect(launch("mount")).To(Succeed())
			_, args, _, _ = runner.RunArgsForCall(1)
			Expect(args).To(HaveExactElements(
				"--no-agent", "mount", "--foreground", "--cache-dir", "/cache", "--cache-size", "1024", "--backup-meta", "0", "--no-usage-report",
				"--no-bgjob", "postgres://identity:@database.internal:5432/juicefs", "/mount"))
		})
		It("leaves the flag out of other modes", func() {
			cfg.Volume.NoBGJob = true
			Expect(launch("format")).To(Succeed())
			Expect(launch("quota", "/cf-volumes/instance", "2", "100")).To(Succeed())
			for call := 0; call < runner.RunCallCount(); call++ {
				_, args, _, _ := runner.RunArgsForCall(call)
				Expect(args).NotTo(ContainElement("--no-bgjob"))
			}
		})
		It("reads the setting from the rendered configuration", func() {
			Expect(os.WriteFile(path, []byte(`{"metadata":{"type":"postgres","host":"database.internal","user":"identity","database":"juicefs"},"storage":{"type":"wasb","bucket":"https://container.blob.core.windows.net","access_key":"account"},"volume":{"name":"volume","mountPoint":"/mount","noBGJob":true}}`), 0600)).To(Succeed())
			Expect(runWith("mount", path, runner, signals, func() error { return nil })).To(Succeed())
			_, args, _, _ := runner.RunArgsForCall(0)
			Expect(args).To(ContainElement("--no-bgjob"))
		})
	})
	Describe("metadata backup interval", func() {
		It("passes the configured interval in seconds", func() {
			cfg.Volume.BackupMeta = 3600
			Expect(launch("mount")).To(Succeed())
			_, args, _, _ := runner.RunArgsForCall(0)
			Expect(args).To(ContainElements("--backup-meta", "3600"))
		})
		It("turns the backup off when no interval is set", func() {
			Expect(launch("mount")).To(Succeed())
			_, args, _, _ := runner.RunArgsForCall(0)
			Expect(args).To(ContainElements("--backup-meta", "0"))
		})
		It("accepts the shortest interval JuiceFS allows", func() {
			cfg.Volume.BackupMeta = 300
			Expect(launch("mount")).To(Succeed())
		})
		DescribeTable("rejects an interval JuiceFS would refuse or misread", func(seconds int) {
			cfg.Volume.BackupMeta = seconds
			Expect(launch("mount")).To(MatchError(MatchRegexp("invalid backup meta interval")))
			Expect(runner.RunCallCount()).To(BeZero())
		},
			Entry("negative", -1),
			Entry("under five minutes", 299),
			Entry("above one year", 31536001),
		)
		It("reads the interval from the rendered configuration", func() {
			Expect(os.WriteFile(path, []byte(`{"metadata":{"type":"postgres","host":"database.internal","user":"identity","database":"juicefs"},"storage":{"type":"wasb","bucket":"https://container.blob.core.windows.net","access_key":"account"},"volume":{"name":"volume","mountPoint":"/mount","backupMeta":3600}}`), 0600)).To(Succeed())
			Expect(runWith("mount", path, runner, signals, func() error { return nil })).To(Succeed())
			_, args, _, _ := runner.RunArgsForCall(0)
			Expect(args).To(ContainElements("--backup-meta", "3600"))
		})
	})
	Describe("metrics address", func() {
		It("leaves the JuiceFS default in place when none is set", func() {
			Expect(launch("mount")).To(Succeed())
			_, args, _, _ := runner.RunArgsForCall(0)
			Expect(args).NotTo(ContainElement("--metrics"))
		})
		It("passes the configured address", func() {
			cfg.Volume.MetricsAddress = "127.0.0.1:9569"
			Expect(launch("mount")).To(Succeed())
			_, args, _, _ := runner.RunArgsForCall(0)
			Expect(args).To(ContainElements("--metrics", "127.0.0.1:9569"))
		})
		It("leaves the flag out of other modes", func() {
			cfg.Volume.MetricsAddress = "127.0.0.1:9569"
			Expect(launch("format")).To(Succeed())
			Expect(launch("quota", "/cf-volumes/instance", "2", "100")).To(Succeed())
			for call := 0; call < runner.RunCallCount(); call++ {
				_, args, _, _ := runner.RunArgsForCall(call)
				Expect(args).NotTo(ContainElement("--metrics"))
			}
		})
		DescribeTable("rejects an address that is not host and port", func(address string) {
			cfg.Volume.MetricsAddress = address
			Expect(launch("mount")).To(MatchError(MatchRegexp("invalid metrics address")))
			Expect(runner.RunCallCount()).To(BeZero())
		},
			Entry("no port", "127.0.0.1"),
			Entry("port not a number", "127.0.0.1:metrics"),
			Entry("port out of range", "127.0.0.1:70000"),
			Entry("port zero", "127.0.0.1:0"),
			Entry("a flag in disguise", "--no-bgjob"),
		)
		It("reads the address from the rendered configuration", func() {
			Expect(os.WriteFile(path, []byte(`{"metadata":{"type":"postgres","host":"database.internal","user":"identity","database":"juicefs"},"storage":{"type":"wasb","bucket":"https://container.blob.core.windows.net","access_key":"account"},"volume":{"name":"volume","mountPoint":"/mount","metricsAddress":"127.0.0.1:9569"}}`), 0600)).To(Succeed())
			Expect(runWith("mount", path, runner, signals, func() error { return nil })).To(Succeed())
			_, args, _, _ := runner.RunArgsForCall(0)
			Expect(args).To(ContainElements("--metrics", "127.0.0.1:9569"))
		})
	})
	Describe("settings an existing filesystem keeps", func() {
		var logs *bytes.Buffer
		BeforeEach(func() {
			logs = &bytes.Buffer{}
			log.SetOutput(logs)
			DeferCleanup(func() { log.SetOutput(os.Stderr) })
			cfg.Volume.Compression = "lz4"
		})
		It("reads the stored settings with the credentials of the format run, and stays quiet on a match", func() {
			runner.OutputReturns([]byte(`{"Name":"volume","Compression":"lz4"}`), nil)
			Expect(launch("format")).To(Succeed())
			Expect(runner.OutputCallCount()).To(Equal(1))
			executable, args, env, ch := runner.OutputArgsForCall(0)
			Expect(executable).To(Equal("/var/vcap/packages/juicefs/bin/juicefs"))
			Expect(args).To(Equal([]string{"--no-agent", "config", "postgres://identity:@database.internal:5432/juicefs"}))
			Expect(env).To(ContainElement("META_PASSWORD=db-secret"))
			Expect(ch).To(Equal((<-chan os.Signal)(signals)))
			Expect(logs.String()).To(BeEmpty())
		})
		It("logs one line when the filesystem was formatted with another algorithm", func() {
			runner.OutputReturns([]byte(`{"Name":"volume","Compression":"zstd"}`), nil)
			Expect(launch("format")).To(Succeed())
			Expect(logs.String()).To(ContainSubstring(`configured compression "lz4" differs from the existing filesystem's compression "zstd"; the filesystem keeps "zstd" because JuiceFS cannot change compression after format`))
			Expect(strings.Count(logs.String(), "\n")).To(Equal(1))
		})
		It("treats a stored empty algorithm as none", func() {
			runner.OutputReturns([]byte(`{"Name":"volume"}`), nil)
			Expect(launch("format")).To(Succeed())
			Expect(logs.String()).To(ContainSubstring(`existing filesystem's compression "none"`))
			cfg.Volume.Compression = "none"
			logs.Reset()
			Expect(launch("format")).To(Succeed())
			Expect(logs.String()).To(BeEmpty())
		})
		It("does not fail the start when it cannot read the settings", func() {
			runner.OutputReturns(nil, errors.New("metadata unavailable"))
			Expect(launch("format")).To(Succeed())
			Expect(logs.String()).To(ContainSubstring("cannot compare format settings with the existing filesystem: juicefs config: metadata unavailable"))
			runner.OutputReturns([]byte(`not json`), nil)
			logs.Reset()
			Expect(launch("format")).To(Succeed())
			Expect(logs.String()).To(ContainSubstring("cannot compare format settings with the existing filesystem: decode juicefs config output"))
		})
		It("logs one line for each other setting that differs", func() {
			cfg.Volume.BlockSizeKiB = new(int)
			*cfg.Volume.BlockSizeKiB = 1024
			cfg.Volume.HashPrefix = new(bool)
			*cfg.Volume.HashPrefix = true
			runner.OutputReturns([]byte(`{"Compression":"lz4","BlockSize":4096}`), nil)
			Expect(launch("format")).To(Succeed())
			Expect(logs.String()).To(ContainSubstring(`configured block size "1024 KiB" differs from the existing filesystem's block size "4096 KiB"; the filesystem keeps "4096 KiB" because JuiceFS cannot change block size after format`))
			Expect(logs.String()).To(ContainSubstring(`configured hash prefix "true" differs from the existing filesystem's hash prefix "false"; the filesystem keeps "false" because JuiceFS cannot change hash prefix after format`))
			Expect(strings.Count(logs.String(), "\n")).To(Equal(2))
		})
		It("compares the block size and hash prefix without a configured compression", func() {
			cfg.Volume.Compression = ""
			cfg.Volume.BlockSizeKiB = new(int)
			*cfg.Volume.BlockSizeKiB = 4096
			cfg.Volume.HashPrefix = new(bool)
			runner.OutputReturns([]byte(`{"BlockSize":4096,"HashPrefix":true}`), nil)
			Expect(launch("format")).To(Succeed())
			Expect(runner.OutputCallCount()).To(Equal(1))
			Expect(logs.String()).To(ContainSubstring(`configured hash prefix "false" differs from the existing filesystem's hash prefix "true"`))
			Expect(logs.String()).NotTo(ContainSubstring("compression"))
			Expect(logs.String()).NotTo(ContainSubstring("block size"))
		})
		It("does not read the settings when no compression is configured, the format failed, or the mode is not format", func() {
			cfg.Volume.Compression = ""
			Expect(launch("format")).To(Succeed())
			cfg.Volume.Compression = "lz4"
			runner.RunReturns(errors.New("backend unavailable"))
			Expect(launch("format")).NotTo(Succeed())
			runner.RunReturns(nil)
			Expect(launch("mount")).To(Succeed())
			Expect(runner.OutputCallCount()).To(BeZero())
		})
	})
	It("mounts only the requested subdirectory in the foreground", func() {
		cfg.Volume.Subdir = "/cf-volumes/instance"
		Expect(launch("mount")).To(Succeed())
		_, args, _, _ := runner.RunArgsForCall(0)
		Expect(args).To(ContainElements("--foreground", "--subdir", "/cf-volumes/instance", "--no-usage-report", "/mount"))
	})
	It("leaves the subdirectory flag out when none is configured", func() {
		cfg.Volume.Subdir = ""
		Expect(launch("mount")).To(Succeed())
		_, args, _, _ := runner.RunArgsForCall(0)
		Expect(args).NotTo(ContainElement("--subdir"))
		Expect(args).NotTo(ContainElement(""))
	})
	It("maps every user to the configured account on mount", func() {
		Expect(launch("mount")).To(Succeed())
		_, args, _, _ := runner.RunArgsForCall(0)
		Expect(args).NotTo(ContainElement("--all-squash"))
		cfg.Volume.AllSquash = "2000:2000"
		cfg.Volume.CacheSizeMiB = 1024
		Expect(launch("mount")).To(Succeed())
		_, args, _, _ = runner.RunArgsForCall(1)
		Expect(args).To(HaveExactElements(
			"--no-agent", "mount", "--foreground", "--cache-dir", "/cache", "--cache-size", "1024", "--backup-meta", "0", "--no-usage-report",
			"--all-squash", "2000:2000", "postgres://identity:@database.internal:5432/juicefs", "/mount"))
	})
	It("does not squash users when it formats a filesystem or sets a quota", func() {
		cfg.Volume.AllSquash = "2000:2000"
		Expect(launch("format")).To(Succeed())
		Expect(launch("quota", "/cf-volumes/instance", "2", "100")).To(Succeed())
		for call := 0; call < runner.RunCallCount(); call++ {
			_, args, _, _ := runner.RunArgsForCall(call)
			Expect(args).NotTo(ContainElement("--all-squash"))
		}
	})
	DescribeTable("accepts only uid:gid pairs that fit a signed 32-bit integer", func(value string, valid bool) {
		cfg.Volume.AllSquash = value
		err := launch("mount")
		if valid {
			Expect(err).NotTo(HaveOccurred())
			Expect(runner.RunCallCount()).To(Equal(1))
			return
		}
		Expect(err).To(MatchError(ContainSubstring("invalid all-squash")))
		Expect(runner.RunCallCount()).To(BeZero())
	},
		Entry("typical account", "2000:2000", true),
		Entry("largest IDs", "2147483647:2147483647", true),
		Entry("missing gid", "2000", false),
		Entry("empty gid", "2000:", false),
		Entry("empty uid", ":2000", false),
		Entry("non-numeric", "a:b", false),
		Entry("negative", "-1:2000", false),
		Entry("signed", "+2000:2000", false),
		Entry("extra field", "2000:2000:1", false),
		Entry("padded", " 2000:2000", false),
		Entry("uid above the signed range", "2147483648:2000", false),
		Entry("gid above the signed range", "2000:2147483648", false),
		Entry("uid of the garden container root", "4294967294:4294967294", false),
		Entry("uid 0, which JuiceFS replaces with the nobody account", "0:2000", false),
		Entry("gid 0, which JuiceFS replaces with the nobody account", "2000:0", false),
	)
	It("turns off the JuiceFS debug agent for mounts, formats, and config", func() {
		cfg.Volume.TrashDays = new(int)
		cfg.Volume.Compression = "lz4"
		runner.OutputReturns([]byte(`{"Compression":"lz4"}`), nil)
		Expect(launch("mount")).To(Succeed())
		Expect(launch("format")).To(Succeed())
		// --no-agent is a global option, so it comes before the command.
		for call, command := range []string{"mount", "format", "config"} {
			_, args, _, _ := runner.RunArgsForCall(call)
			Expect(args[:2]).To(Equal([]string{"--no-agent", command}))
		}
		_, args, _, _ := runner.OutputArgsForCall(0)
		Expect(args[:2]).To(Equal([]string{"--no-agent", "config"}))
		Expect(launch("quota", "/cf-volumes/instance", "2", "100")).To(Succeed())
		_, args, _, _ = runner.RunArgsForCall(3)
		Expect(args).NotTo(ContainElement("--no-agent"))
	})
	DescribeTable("passes the configured disk cache size to mount", func(volume, expected string) {
		data := `{"metadata":{"type":"postgres","host":"db","user":"user","database":"jfs"},"storage":{"type":"s3","bucket":"https://bucket.example"},"volume":` + volume + `}`
		Expect(os.WriteFile(path, []byte(data), 0600)).To(Succeed())
		Expect(runWith("mount", path, runner, signals, func() error { return nil })).To(Succeed())
		_, args, _, _ := runner.RunArgsForCall(0)
		i := slices.Index(args, "--cache-size")
		Expect(i).To(BeNumerically(">=", 0))
		Expect(args[i+1]).To(Equal(expected))
	},
		Entry("existing configuration", `{}`, "1024"),
		Entry("larger per-volume cache", `{"cacheSizeMiB":4096}`, "4096"),
		Entry("disabled disk cache", `{"cacheSizeMiB":0}`, "0"),
	)
	It("applies quotas with all requested limits", func() {
		Expect(launch("quota", "/cf-volumes/instance", "2", "100")).To(Succeed())
		_, args, _, _ := runner.RunArgsForCall(0)
		Expect(args[:8]).To(Equal([]string{"quota", "set", "--path", "/cf-volumes/instance", "--capacity", "2", "--inodes", "100"}))
	})
	DescribeTable("builds operator commands against the configured filesystem", func(extra []string, want []string) {
		Expect(launch("admin", extra...)).To(Succeed())
		executable, args, env, _ := runner.RunArgsForCall(0)
		Expect(executable).To(Equal("/var/vcap/packages/juicefs/bin/juicefs"))
		Expect(args).To(Equal(append(want, "postgres://identity:@database.internal:5432/juicefs")))
		Expect(env).To(ContainElement("META_PASSWORD=db-secret"))
	},
		Entry("status", []string{"status"}, []string{"status"}),
		Entry("status with the long option", []string{"status", "--more"}, []string{"status", "--more"}),
		Entry("status with the short option", []string{"status", "-m"}, []string{"status", "--more"}),
		Entry("config", []string{"config"}, []string{"config"}),
		Entry("gc", []string{"gc"}, []string{"gc", "--threads", "10"}),
		Entry("gc that deletes", []string{"gc", "--delete"}, []string{"gc", "--delete", "--threads", "10"}),
		Entry("gc with fewer threads", []string{"gc", "--delete", "--threads", "4"}, []string{"gc", "--delete", "--threads", "4"}),
		Entry("gc with options in any order", []string{"gc", "--compact", "--threads=1", "--delete"}, []string{"gc", "--compact", "--delete", "--threads", "1"}),
		Entry("gc with the short threads option", []string{"gc", "-p", "10"}, []string{"gc", "--threads", "10"}),
	)
	DescribeTable("refuses operator commands that could change the filesystem or exhaust the object store", func(extra ...string) {
		Expect(launch("admin", extra...)).NotTo(Succeed())
		Expect(runner.RunCallCount()).To(BeZero())
	},
		Entry("no command"),
		Entry("rmr", "rmr"),
		Entry("destroy", "destroy"),
		Entry("status of one session", "status", "--session", "1"),
		Entry("config that changes a setting", "config", "--trash-days", "1"),
		Entry("gc above the thread limit", "gc", "--threads", "20"),
		Entry("gc with no threads", "gc", "--threads", "0"),
		Entry("gc with a threads value that is not a number", "gc", "--threads=x"),
		Entry("gc with a threads option that has no value", "gc", "--threads"),
		Entry("gc with an unknown option", "gc", "--dry"),
	)
	It("rejects invalid operations and escaping paths before executing", func() {
		Expect(launch("unknown")).NotTo(Succeed())
		Expect(launch("quota", "/outside", "1", "2")).NotTo(Succeed())
		Expect(launch("quota")).NotTo(Succeed())
		cfg.Volume.Subdir = "/cf-volumes/../other"
		Expect(launch("mount")).NotTo(Succeed())
		Expect(runner.RunCallCount()).To(BeZero())
	})
	It("requires the FUSE device for mounting and propagates runner errors", func() {
		Expect(launch("format")).To(Succeed())
		runner.RunReturns(errors.New("child failed"))
		Expect(launch("format")).To(MatchError("child failed"))
		Expect(runWith("mount", path, runner, signals, func() error { return errors.New("no fuse") })).To(MatchError("no fuse"))
	})
	It("rejects missing or malformed configuration and invalid backends", func() {
		Expect(runWith("format", path, runner, signals, nil)).NotTo(Succeed())
		Expect(os.WriteFile(path, []byte("bad json"), 0600)).To(Succeed())
		Expect(runWith("format", path, runner, signals, nil)).NotTo(Succeed())
		cfg.Metadata.Type = "bad"
		Expect(launch("format")).NotTo(Succeed())
		cfg.Metadata.Type = "postgres"
		cfg.Metadata.Host = ""
		Expect(launch("format")).NotTo(Succeed())
		cfg.Metadata.Host = "host"
		cfg.Storage.Type = "invalid"
		Expect(launch("format")).NotTo(Succeed())
		cfg.Storage.Type = "wasb"
		cfg.Storage.Bucket = "file:///bucket"
		Expect(launch("format")).NotTo(Succeed())
	})
	It("supports legacy postgres and WebDAV configuration and custom trust", func() {
		cfg.Metadata.Type = ""
		cfg.Postgres.Host = "legacy"
		cfg.Postgres.User = "user"
		cfg.Postgres.Database = "db"
		cfg.Postgres.Password = "legacy-secret"
		cfg.Postgres.Port = "5432"
		cfg.Storage.Type = ""
		cfg.Blobstore.Hostname = "blob"
		cfg.Blobstore.Port = "4443"
		cfg.Blobstore.User = "user"
		cfg.Blobstore.Password = "blob-secret"
		cfg.Blobstore.CAFile = "/legacy-ca"
		Expect(launch("format")).To(Succeed())
		_, _, env, _ := runner.RunArgsForCall(0)
		Expect(env).To(ContainElements("META_PASSWORD=legacy-secret", "SECRET_KEY=blob-secret", "SSL_CERT_FILE=/legacy-ca"))
		cfg.Storage.Type = "webdav"
		cfg.Storage.Bucket = "https://blob/admin/"
		cfg.Storage.CACert = "pem"
		cfg.Storage.CAFile = "/custom-ca"
		Expect(launch("format")).To(Succeed())
		_, _, env, _ = runner.RunArgsForCall(2)
		Expect(env).To(ContainElement("SSL_CERT_FILE=/custom-ca"))
	})
	It("restricts credentials to the selected managed identity", func() {
		cfg.Storage.ManagedIdentity = true
		env, err := storageEnvironment(cfg, []string{"PATH=/bin", "AZURE_CLIENT_ID=wrong", "AZURE_TOKEN_CREDENTIALS=EnvironmentCredential"})
		Expect(err).NotTo(HaveOccurred())
		Expect(env).To(ConsistOf("PATH=/bin", "AZURE_TOKEN_CREDENTIALS=ManagedIdentityCredential"))
		cfg.Storage.ManagedIdentityClientID = "selected"
		env, err = storageEnvironment(cfg, nil)
		Expect(err).NotTo(HaveOccurred())
		Expect(env).To(ContainElement("AZURE_CLIENT_ID=selected"))
		_, err = storageEnvironment(cfg, []string{"AZURE_STORAGE_CONNECTION_STRING=secret"})
		Expect(err).To(HaveOccurred())
		Expect(launch("format")).To(Succeed())
		_, _, env, _ = runner.RunArgsForCall(0)
		Expect(env).To(ContainElement("AZURE_CLIENT_ID=selected"))
	})
	DescribeTable("rejects conflicting managed identity settings", func(change func(*config)) {
		cfg.Storage.ManagedIdentity = true
		change(&cfg)
		_, err := storageEnvironment(cfg, nil)
		Expect(err).To(HaveOccurred())
	},
		Entry("wrong backend", func(c *config) { c.Storage.Type = "s3" }), Entry("insecure endpoint", func(c *config) { c.Storage.Bucket = "http://blob" }), Entry("account key", func(c *config) { c.Storage.SecretKey = "key" }), Entry("SAS", func(c *config) { c.Storage.SessionToken = "sas" }), Entry("missing account", func(c *config) { c.Storage.AccessKey = "" }), Entry("disabled", func(c *config) { c.Storage.ManagedIdentity = false; c.Storage.ManagedIdentityClientID = "id" }))
	It("rejects reserved MySQL characters", func() {
		cfg.Metadata.Type = "mysql"
		cfg.Metadata.User = "bad@user"
		_, err := metadataURL(cfg)
		Expect(err).To(HaveOccurred())
	})
})
