package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"log"
	"os"
	"path/filepath"
	"slices"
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
		Expect(args).To(Equal([]string{"format", "--no-update", "--storage", "wasb", "--bucket", cfg.Storage.Bucket, "postgres://identity:@database.internal:5432/juicefs", "volume"}))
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
			Expect(args).To(Equal([]string{"format", "--no-update", "--storage", "wasb", "--bucket", cfg.Storage.Bucket, "--trash-days", "0", "--compress", "lz4", metaURL, "volume"}))
			Expect(ch).To(Equal((<-chan os.Signal)(signals)))
			executable, args, configEnv, ch := runner.RunArgsForCall(1)
			Expect(executable).To(Equal("/var/vcap/packages/juicefs/bin/juicefs"))
			Expect(args).To(Equal([]string{"config", "--trash-days", "0", "--yes", metaURL}))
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
			Expect(args).To(Equal([]string{"config", "--trash-days", "7", "--yes", metaURL}))
		})
		It("changes nothing about either setting when the configuration omits them", func() {
			Expect(launch("format")).To(Succeed())
			Expect(runner.RunCallCount()).To(Equal(1))
			_, args, _, _ := runner.RunArgsForCall(0)
			Expect(args).NotTo(ContainElements("--trash-days", "--compress"))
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
				"--no-agent", "mount", "--foreground", "--subdir", "", "--cache-dir", "/cache", "--cache-size", "1024", "--backup-meta", "0", "--no-usage-report",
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
	Describe("compression of an existing filesystem", func() {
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
			Expect(args).To(Equal([]string{"config", "postgres://identity:@database.internal:5432/juicefs"}))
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
			Expect(logs.String()).To(ContainSubstring("cannot compare compression with the existing filesystem: juicefs config: metadata unavailable"))
			runner.OutputReturns([]byte(`not json`), nil)
			logs.Reset()
			Expect(launch("format")).To(Succeed())
			Expect(logs.String()).To(ContainSubstring("cannot compare compression with the existing filesystem: decode juicefs config output"))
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
	It("maps every user to the configured account on mount", func() {
		Expect(launch("mount")).To(Succeed())
		_, args, _, _ := runner.RunArgsForCall(0)
		Expect(args).NotTo(ContainElement("--all-squash"))
		cfg.Volume.AllSquash = "2000:2000"
		cfg.Volume.CacheSizeMiB = 1024
		Expect(launch("mount")).To(Succeed())
		_, args, _, _ = runner.RunArgsForCall(1)
		Expect(args).To(HaveExactElements(
			"--no-agent", "mount", "--foreground", "--subdir", "", "--cache-dir", "/cache", "--cache-size", "1024", "--backup-meta", "0", "--no-usage-report",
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
	It("turns off the JuiceFS debug agent for mounts only", func() {
		Expect(launch("mount")).To(Succeed())
		_, args, _, _ := runner.RunArgsForCall(0)
		// --no-agent is a global option, so it comes before the mount command.
		Expect(args[:2]).To(Equal([]string{"--no-agent", "mount"}))
		Expect(launch("format")).To(Succeed())
		_, args, _, _ = runner.RunArgsForCall(1)
		Expect(args).NotTo(ContainElement("--no-agent"))
		Expect(launch("quota", "/cf-volumes/instance", "2", "100")).To(Succeed())
		_, args, _, _ = runner.RunArgsForCall(2)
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
		_, _, env, _ = runner.RunArgsForCall(1)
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
