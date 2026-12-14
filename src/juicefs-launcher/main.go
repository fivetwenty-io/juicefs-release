// juicefs-launcher runs the JuiceFS CLI with the backend configuration,
// credentials, and CA trust rendered by BOSH.
package main

import (
	"encoding/json"
	"fmt"
	"log"
	"net"
	"net/url"
	"os"
	"os/signal"
	"slices"
	"strconv"
	"strings"
	"syscall"

	"github.com/cloudfoundry/juicefs-release/src/juicefs-launcher/internal/command"
)

type config struct {
	Metadata struct {
		Type, Host, Database, User, Password, Options string
		Port                                          int
	} `json:"metadata"`
	Storage struct {
		Type, Bucket            string
		AccessKey               string `json:"access_key"`
		SecretKey               string `json:"secret_key"`
		SessionToken            string `json:"session_token"`
		CACert                  string `json:"ca_cert"`
		CAFile                  string
		ManagedIdentity         bool   `json:"managed_identity"`
		ManagedIdentityClientID string `json:"managed_identity_client_id"`
	} `json:"storage"`
	Postgres struct {
		Host, Port, Database, User, Password string
	} `json:"postgres"`
	Blobstore struct {
		Hostname, Port, User, Password, CAFile string
	} `json:"blobstore"`
	Volume struct {
		Name, MountPoint, CacheDir, Subdir string
		CacheSizeMiB                       uint64 `json:"cacheSizeMiB"`
		// AllSquash, when set as "<uid>:<gid>", makes a mount present every
		// caller to JuiceFS as that one account.
		AllSquash string `json:"allSquash"`
		// TrashDays is the trash retention that format gives a new filesystem
		// and config converges on an existing one. Without it, the launcher
		// leaves the retention to JuiceFS.
		TrashDays *int `json:"trashDays"`
		// Compression is the block compression of a new filesystem. JuiceFS
		// cannot change it on an existing filesystem. Without it, JuiceFS
		// picks its default.
		Compression string `json:"compression"`
		// NoBGJob turns off the client's background jobs (trash expiry, slice
		// cleanup, and stale session cleanup) for a mount that must not own them.
		NoBGJob bool `json:"noBGJob"`
	} `json:"volume"`
}

// maxTrashDays keeps the retention far below the point where JuiceFS's
// time.Duration arithmetic for trash expiry overflows.
const maxTrashDays = 36500

// compressions are the algorithms JuiceFS accepts for format --compress.
var compressions = []string{"lz4", "zstd", "none"}

// formatSettings validates the trash retention and compression for a format.
func formatSettings(cfg config) error {
	if days := cfg.Volume.TrashDays; days != nil && (*days < 0 || *days > maxTrashDays) {
		return fmt.Errorf("invalid trash days %d: want 0 to %d", *days, maxTrashDays)
	}
	if c := cfg.Volume.Compression; c != "" && !slices.Contains(compressions, c) {
		return fmt.Errorf("invalid compression %q: want lz4, zstd or none", c)
	}
	return nil
}

// formatCommands returns the juicefs runs that initialize a filesystem.
// format --no-update creates a missing filesystem with the retention and
// compression, and does nothing to an existing one. config then brings the
// retention of an existing filesystem to the configured value, and prints
// "Nothing changed." when it already matches. --yes answers the prompt that
// JuiceFS shows when trash is turned off, because the launcher has no terminal.
func formatCommands(cfg config, metaURL string) ([][]string, error) {
	if err := formatSettings(cfg); err != nil {
		return nil, err
	}
	format := []string{"format", "--no-update", "--storage", cfg.Storage.Type, "--bucket", cfg.Storage.Bucket}
	if cfg.Volume.TrashDays != nil {
		format = append(format, "--trash-days", strconv.Itoa(*cfg.Volume.TrashDays))
	}
	if cfg.Volume.Compression != "" {
		format = append(format, "--compress", cfg.Volume.Compression)
	}
	commands := [][]string{append(format, metaURL, cfg.Volume.Name)}
	if cfg.Volume.TrashDays != nil {
		commands = append(commands, []string{"config", "--trash-days", strconv.Itoa(*cfg.Volume.TrashDays), "--yes", metaURL})
	}
	return commands, nil
}

// runSequence runs the commands in order and stops at the first failure. A stop
// signal that arrives between two commands stops the sequence before the next
// one starts, so a launcher that was told to stop never begins another step.
func runSequence(runner command.Runner, commands [][]string, env []string, signals <-chan os.Signal) error {
	for i, args := range commands {
		if i > 0 {
			select {
			case sig := <-signals:
				return fmt.Errorf("stopped by %s before juicefs %s", sig, args[0])
			default:
			}
		}
		if err := runner.Run(juicefsBinary, args, env, signals); err != nil {
			if i > 0 {
				return fmt.Errorf("juicefs %s: %w", args[0], err)
			}
			return err
		}
	}
	return nil
}

const juicefsBinary = "/var/vcap/packages/juicefs/bin/juicefs"

// validateSquash accepts "<uid>:<gid>" where both IDs are from 1 to
// 2147483647. The SQL metadata engines map JuiceFS's 32-bit unsigned IDs to a
// signed INT column, so a create by a larger ID fails with EIO. JuiceFS
// replaces an ID of 0 with the nobody account, so a configured 0 would not be
// honored.
func validateSquash(value string) error {
	uid, gid, ok := strings.Cut(value, ":")
	if ok {
		uidNumber, uidErr := strconv.ParseUint(uid, 10, 31)
		gidNumber, gidErr := strconv.ParseUint(gid, 10, 31)
		if uidErr == nil && gidErr == nil && uidNumber > 0 && gidNumber > 0 {
			return nil
		}
	}
	return fmt.Errorf("invalid all-squash %q: want <uid>:<gid> with each ID from 1 to 2147483647", value)
}

// normalizeCompression maps the names JuiceFS accepts onto one spelling.
// JuiceFS omits an empty algorithm from the stored settings, which means none.
func normalizeCompression(value string) string {
	if value = strings.ToLower(value); value != "" {
		return value
	}
	return "none"
}

// reportCompressionDrift logs one line when the configured compression differs
// from the one the filesystem was formatted with. The check is advisory, so a
// failure to read the stored settings is logged and never fails the start.
func reportCompressionDrift(runner command.Runner, configured, metaURL string, env []string, signals <-chan os.Signal) {
	output, err := runner.Output(juicefsBinary, []string{"config", metaURL}, env, signals)
	if err != nil {
		log.Printf("cannot compare compression with the existing filesystem: juicefs config: %v", err)
		return
	}
	var stored struct{ Compression string }
	if err := json.Unmarshal(output, &stored); err != nil {
		log.Printf("cannot compare compression with the existing filesystem: decode juicefs config output: %v", err)
		return
	}
	configured, existing := normalizeCompression(configured), normalizeCompression(stored.Compression)
	if configured != existing {
		log.Printf("configured compression %q differs from the existing filesystem's compression %q; the filesystem keeps %q because JuiceFS cannot change compression after format", configured, existing, existing)
	}
}

// maxGCThreads caps operator gc runs at the JuiceFS default. gc lists every
// object in the shared bucket and deletes with this many workers, and higher
// counts can exhaust DNS lookups against the object store.
const maxGCThreads = 10

// adminCommand builds an operator command against the configured filesystem.
// It allows the read-only status and config views, and gc with a bounded
// thread count, so operators need not assemble the metadata URL and secrets
// themselves.
func adminCommand(extra []string, metaURL string) ([]string, error) {
	if len(extra) == 0 {
		return nil, fmt.Errorf("admin requires status, config or gc")
	}
	sub, flags := extra[0], extra[1:]
	args := []string{sub}
	switch sub {
	case "status":
		for _, flag := range flags {
			if flag != "--more" && flag != "-m" {
				return nil, fmt.Errorf("admin status accepts only --more, not %q", flag)
			}
			args = append(args, "--more")
		}
	case "config":
		if len(flags) != 0 {
			return nil, fmt.Errorf("admin config only shows settings; change them through job properties")
		}
	case "gc":
		threads := maxGCThreads
		for i := 0; i < len(flags); i++ {
			flag := flags[i]
			value := ""
			switch {
			case flag == "--delete" || flag == "--compact":
				args = append(args, flag)
				continue
			case flag == "--threads" || flag == "-p":
				if i+1 >= len(flags) {
					return nil, fmt.Errorf("admin gc %s requires a value", flag)
				}
				i++
				value = flags[i]
			case strings.HasPrefix(flag, "--threads="):
				value = strings.TrimPrefix(flag, "--threads=")
			default:
				return nil, fmt.Errorf("admin gc accepts --delete, --compact and --threads N, not %q", flag)
			}
			n, err := strconv.Atoi(value)
			if err != nil || n < 1 || n > maxGCThreads {
				return nil, fmt.Errorf("admin gc threads must be 1 to %d, not %q", maxGCThreads, value)
			}
			threads = n
		}
		args = append(args, "--threads", strconv.Itoa(threads))
	default:
		return nil, fmt.Errorf("admin requires status, config or gc, not %q", sub)
	}
	return append(args, metaURL), nil
}

func metadataURL(cfg config) (string, error) {
	m := cfg.Metadata
	if m.Type == "" {
		m.Type, m.Host, m.Database, m.User, m.Password, m.Options = "postgres", cfg.Postgres.Host, cfg.Postgres.Database, cfg.Postgres.User, cfg.Postgres.Password, "sslmode=disable"
		_, _ = fmt.Sscan(cfg.Postgres.Port, &m.Port)
	}
	if m.Host == "" || m.User == "" || m.Database == "" {
		return "", fmt.Errorf("metadata host, user and database are required")
	}
	if m.Port == 0 {
		if m.Type == "mysql" {
			m.Port = 3306
		} else {
			m.Port = 5432
		}
	}
	host := net.JoinHostPort(m.Host, fmt.Sprint(m.Port))
	var result string
	switch m.Type {
	case "postgres":
		result = (&url.URL{Scheme: "postgres", User: url.UserPassword(m.User, ""), Host: host, Path: "/" + m.Database}).String()
	case "mysql":
		if strings.ContainsAny(m.User, ":@/()") || strings.ContainsAny(m.Database, "?/#") {
			return "", fmt.Errorf("invalid MySQL user or database")
		}
		result = fmt.Sprintf("mysql://%s:@(%s)/%s", m.User, host, m.Database)
	default:
		return "", fmt.Errorf("unsupported metadata type %q", m.Type)
	}
	if m.Options != "" {
		result += "?" + m.Options
	}
	return result, nil
}

func validateStorage(kind, bucket string) error {
	if kind != "webdav" && kind != "s3" && kind != "wasb" {
		return fmt.Errorf("unsupported storage type %q", kind)
	}
	endpoint, err := url.Parse(bucket)
	if err != nil || endpoint.Host == "" || (endpoint.Scheme != "https" && endpoint.Scheme != "http") {
		return fmt.Errorf("storage bucket must be an HTTP(S) URL")
	}
	return nil
}

// storageEnvironment makes managed identity explicit and excludes credential
// sources that would otherwise take precedence in the upstream Azure client.
func storageEnvironment(cfg config, inherited []string) ([]string, error) {
	if !cfg.Storage.ManagedIdentity {
		if cfg.Storage.ManagedIdentityClientID != "" {
			return nil, fmt.Errorf("managed_identity_client_id requires managed_identity")
		}
		return inherited, nil
	}
	if cfg.Storage.Type != "wasb" || !strings.HasPrefix(cfg.Storage.Bucket, "https://") {
		return nil, fmt.Errorf("managed identity requires wasb storage with an HTTPS bucket")
	}
	if cfg.Storage.AccessKey == "" || cfg.Storage.SecretKey != "" || cfg.Storage.SessionToken != "" {
		return nil, fmt.Errorf("managed identity requires the Azure account name and no account key or SAS token")
	}
	env := make([]string, 0, len(inherited)+2)
	for _, entry := range inherited {
		key, value, _ := strings.Cut(entry, "=")
		if key == "AZURE_STORAGE_CONNECTION_STRING" && value != "" {
			return nil, fmt.Errorf("AZURE_STORAGE_CONNECTION_STRING conflicts with managed identity")
		}
		if key != "AZURE_CLIENT_ID" && key != "AZURE_TOKEN_CREDENTIALS" {
			env = append(env, entry)
		}
	}
	env = append(env, "AZURE_TOKEN_CREDENTIALS=ManagedIdentityCredential")
	if cfg.Storage.ManagedIdentityClientID != "" {
		env = append(env, "AZURE_CLIENT_ID="+cfg.Storage.ManagedIdentityClientID)
	}
	return env, nil
}

func run(mode, configPath string, extra ...string) error {
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, syscall.SIGTERM, syscall.SIGINT)
	defer signal.Stop(signals)
	return runWith(mode, configPath, command.ExecRunner{}, signals, checkFuse, extra...)
}

func checkFuse() error {
	fuse, err := os.OpenFile("/dev/fuse", os.O_RDWR, 0)
	if err != nil {
		return fmt.Errorf("open /dev/fuse: %w", err)
	}
	return fuse.Close()
}

func runWith(mode, configPath string, runner command.Runner, signals <-chan os.Signal, deviceCheck func() error, extra ...string) error {
	contents, err := os.ReadFile(configPath)
	if err != nil {
		return err
	}
	var cfg config
	// The broker mount and older driver configs omit the cache size.
	cfg.Volume.CacheSizeMiB = 1024
	if err = json.Unmarshal(contents, &cfg); err != nil {
		return err
	}
	if mode == "mount" && cfg.Volume.Subdir != "" {
		if !strings.HasPrefix(cfg.Volume.Subdir, "/cf-volumes/") || strings.Contains(cfg.Volume.Subdir, "..") {
			return fmt.Errorf("invalid JuiceFS subdirectory %q", cfg.Volume.Subdir)
		}
	}

	metaURL, err := metadataURL(cfg)
	if err != nil {
		return err
	}
	if cfg.Metadata.Type == "" {
		cfg.Metadata.Password = cfg.Postgres.Password
	}
	if cfg.Storage.Type == "" {
		cfg.Storage.Type, cfg.Storage.Bucket = "webdav", fmt.Sprintf("https://%s:%s/admin/", cfg.Blobstore.Hostname, cfg.Blobstore.Port)
		cfg.Storage.AccessKey, cfg.Storage.SecretKey, cfg.Storage.CAFile = cfg.Blobstore.User, cfg.Blobstore.Password, cfg.Blobstore.CAFile
	}
	if err := validateStorage(cfg.Storage.Type, cfg.Storage.Bucket); err != nil {
		return err
	}
	var commands [][]string
	switch mode {
	case "format":
		if commands, err = formatCommands(cfg, metaURL); err != nil {
			return err
		}
	case "mount":
		// --no-agent is a global option, so it precedes the command. Each mount would
		// otherwise take one of the 40 loopback ports from 6060 for a debug server.
		args := []string{"--no-agent", "mount", "--foreground", "--subdir", cfg.Volume.Subdir, "--cache-dir", cfg.Volume.CacheDir, "--cache-size", fmt.Sprint(cfg.Volume.CacheSizeMiB), "--backup-meta", "0", "--no-usage-report"}
		if cfg.Volume.AllSquash != "" {
			if err := validateSquash(cfg.Volume.AllSquash); err != nil {
				return err
			}
			args = append(args, "--all-squash", cfg.Volume.AllSquash)
		}
		if cfg.Volume.NoBGJob {
			args = append(args, "--no-bgjob")
		}
		commands = [][]string{append(args, metaURL, cfg.Volume.MountPoint)}
	case "quota":
		if len(extra) != 3 || !strings.HasPrefix(extra[0], "/cf-volumes/") || strings.Contains(extra[0], "..") {
			return fmt.Errorf("quota requires instance path, capacity and inodes")
		}
		commands = [][]string{{"quota", "set", "--path", extra[0], "--capacity", extra[1], "--inodes", extra[2], metaURL}}
	case "admin":
		args, err := adminCommand(extra, metaURL)
		if err != nil {
			return err
		}
		commands = [][]string{args}
	default:
		return fmt.Errorf("unknown mode %q", mode)
	}
	env, err := storageEnvironment(cfg, os.Environ())
	if err != nil {
		return err
	}
	env = append(env, "META_PASSWORD="+cfg.Metadata.Password, "ACCESS_KEY="+cfg.Storage.AccessKey, "SECRET_KEY="+cfg.Storage.SecretKey, "SESSION_TOKEN="+cfg.Storage.SessionToken)
	// The release owns its default trust roots rather than relying on stemcell files.
	env = append(env, "SSL_CERT_FILE=/var/vcap/packages/ca-certificates/certs/ca-certificates.crt", "SSL_CERT_DIR=/var/vcap/packages/ca-certificates/no-system-certs")
	if cfg.Storage.CACert != "" && cfg.Storage.CAFile != "" {
		env = append(env, "SSL_CERT_FILE="+cfg.Storage.CAFile)
	} else if cfg.Blobstore.CAFile != "" {
		env = append(env, "SSL_CERT_FILE="+cfg.Blobstore.CAFile)
	}
	if mode == "mount" {
		if err := deviceCheck(); err != nil {
			return err
		}
	}
	if err := runSequence(runner, commands, env, signals); err != nil {
		return err
	}
	if mode == "format" && cfg.Volume.Compression != "" {
		reportCompressionDrift(runner, cfg.Volume.Compression, metaURL, env, signals)
	}
	return nil
}

func main() {
	if len(os.Args) < 3 || (os.Args[1] != "format" && os.Args[1] != "mount" && os.Args[1] != "quota" && os.Args[1] != "admin") {
		fmt.Fprintln(os.Stderr, "usage: juicefs-launcher format|mount|quota|admin CONFIG.json [PATH CAPACITY INODES | status|config|gc ...]")
		os.Exit(2)
	}
	if err := run(os.Args[1], os.Args[2], os.Args[3:]...); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
