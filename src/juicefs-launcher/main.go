// juicefs-launcher runs the JuiceFS CLI with the backend configuration,
// credentials, and CA trust rendered by BOSH.
package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math"
	"net"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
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
		// BlockSizeKiB is the block size of a new filesystem. JuiceFS cannot
		// change it on an existing filesystem. Without it, JuiceFS picks its
		// default.
		BlockSizeKiB *int `json:"blockSizeKiB"`
		// HashPrefix adds a hash prefix to the object names of a new
		// filesystem, which spreads load on object stores that shard by key
		// prefix. JuiceFS cannot change it on an existing filesystem.
		HashPrefix *bool `json:"hashPrefix"`
		// CapacityGiB and Inodes are the hard quotas that format gives a new
		// filesystem and config converges on an existing one. Zero removes a
		// quota. Without them, the launcher leaves the quotas to JuiceFS.
		CapacityGiB *int64 `json:"capacityGiB"`
		Inodes      *int64 `json:"inodes"`
		// UploadLimitMbps and DownloadLimitMbps are the default bandwidth
		// limits of every client, which config converges on the filesystem.
		// Zero removes a limit. Without them, the launcher leaves the limits
		// to JuiceFS.
		UploadLimitMbps   *int64 `json:"uploadLimitMbps"`
		DownloadLimitMbps *int64 `json:"downloadLimitMbps"`
		// NoBGJob turns off the client's background jobs (trash expiry, slice
		// cleanup, and stale session cleanup) for a mount that must not own them.
		NoBGJob bool `json:"noBGJob"`
		// BackupMeta is the interval in seconds between metadata backups to the
		// object storage. 0 turns the backups off.
		BackupMeta int `json:"backupMeta"`
		// MetricsAddress is the host and port where the mount exports Prometheus
		// metrics. Without it, JuiceFS picks its own default.
		MetricsAddress string `json:"metricsAddress"`
		// PidFile, when set, is where a mount records the client before the
		// launcher replaces itself with JuiceFS. The record is one line that
		// holds the PID, the start time in clock ticks since boot, and the
		// boot id. Exec keeps the PID and the start time, so the record names
		// the JuiceFS client, which rewrites its process title and so cannot
		// be found by its arguments.
		PidFile string `json:"pidFile"`
	} `json:"volume"`
	// Encryption is the encryption at rest of the object store data. Format
	// stores the RSA key from RSAKeyFile in the metadata of a new filesystem,
	// and every client decrypts it with Passphrase, which the launcher passes
	// only through the JFS_RSA_PASSPHRASE environment variable.
	Encryption struct {
		RSAKeyFile string `json:"rsaKeyFile"`
		Algo       string `json:"algo"`
		Passphrase string `json:"passphrase"`
	} `json:"encryption"`
}

// maxTrashDays keeps the retention far below the point where JuiceFS's
// time.Duration arithmetic for trash expiry overflows.
const maxTrashDays = 36500

// Metadata backup intervals JuiceFS accepts for mount --backup-meta, in
// seconds. JuiceFS refuses a nonzero interval under five minutes. The upper
// bound keeps the value far from any overflow in its duration arithmetic.
const (
	minBackupMetaSeconds = 300
	maxBackupMetaSeconds = 31536000
)

// validateBackupMeta accepts 0, which turns the backups off, or an interval
// from five minutes to one year.
func validateBackupMeta(seconds int) error {
	if seconds == 0 || (seconds >= minBackupMetaSeconds && seconds <= maxBackupMetaSeconds) {
		return nil
	}
	return fmt.Errorf("invalid backup meta interval %d: want 0 or %d to %d seconds", seconds, minBackupMetaSeconds, maxBackupMetaSeconds)
}

// validateMetricsAddress accepts an empty address, which leaves the JuiceFS
// default in place, or a host and a port from 1 to 65535.
func validateMetricsAddress(address string) error {
	if address == "" {
		return nil
	}
	_, port, err := net.SplitHostPort(address)
	if err == nil {
		number, parseErr := strconv.ParseUint(port, 10, 16)
		if parseErr == nil && number > 0 {
			return nil
		}
	}
	return fmt.Errorf("invalid metrics address %q: want host:port", address)
}

// compressions are the algorithms JuiceFS accepts for format --compress.
var compressions = []string{"lz4", "zstd", "none"}

// encryptAlgos are the algorithms JuiceFS accepts for format --encrypt-algo.
var encryptAlgos = []string{"aes256gcm-rsa", "chacha20-rsa"}

// maxCapacityGiB keeps the capacity quota in bytes within a signed 64-bit integer.
const maxCapacityGiB = math.MaxInt64 >> 30

// JuiceFS rounds a block size down to a power of two and clamps it to this
// range, so the launcher accepts only values that JuiceFS uses as given.
const minBlockSizeKiB, maxBlockSizeKiB = 64, 16384

// formatSettings validates the settings that a format applies.
func formatSettings(cfg config) error {
	if days := cfg.Volume.TrashDays; days != nil && (*days < 0 || *days > maxTrashDays) {
		return fmt.Errorf("invalid trash days %d: want 0 to %d", *days, maxTrashDays)
	}
	if c := cfg.Volume.Compression; c != "" && !slices.Contains(compressions, c) {
		return fmt.Errorf("invalid compression %q: want lz4, zstd or none", c)
	}
	if size := cfg.Volume.BlockSizeKiB; size != nil && (*size < minBlockSizeKiB || *size > maxBlockSizeKiB || *size&(*size-1) != 0) {
		return fmt.Errorf("invalid block size %d KiB: want a power of two from %d to %d", *size, minBlockSizeKiB, maxBlockSizeKiB)
	}
	if capacity := cfg.Volume.CapacityGiB; capacity != nil && (*capacity < 0 || *capacity > maxCapacityGiB) {
		return fmt.Errorf("invalid capacity %d GiB: want 0 to %d", *capacity, maxCapacityGiB)
	}
	if inodes := cfg.Volume.Inodes; inodes != nil && *inodes < 0 {
		return fmt.Errorf("invalid inodes %d: want 0 or more", *inodes)
	}
	if limit := cfg.Volume.UploadLimitMbps; limit != nil && *limit < 0 {
		return fmt.Errorf("invalid upload limit %d Mbps: want 0 or more", *limit)
	}
	if limit := cfg.Volume.DownloadLimitMbps; limit != nil && *limit < 0 {
		return fmt.Errorf("invalid download limit %d Mbps: want 0 or more", *limit)
	}
	if algo := cfg.Encryption.Algo; algo != "" {
		if !slices.Contains(encryptAlgos, algo) {
			return fmt.Errorf("invalid encryption algorithm %q: want aes256gcm-rsa or chacha20-rsa", algo)
		}
		if cfg.Encryption.RSAKeyFile == "" {
			return fmt.Errorf("encryption algorithm %q needs an RSA key file", algo)
		}
	}
	return nil
}

// formatCommands returns the juicefs runs that initialize a filesystem.
// format --no-update creates a missing filesystem with the configured
// settings, and does nothing to an existing one. config then brings the
// object store, retention, quotas, and bandwidth limits to the configured
// values, and prints "Nothing changed." when they already match. --yes
// answers the prompts that JuiceFS shows when trash is turned off or a quota
// is below current usage, because the launcher has no terminal. --no-agent is
// a global option, so it precedes the command, and it keeps each short run
// from taking a loopback port for a debug server.
func formatCommands(cfg config, metaURL string) ([][]string, error) {
	if err := formatSettings(cfg); err != nil {
		return nil, err
	}
	format := []string{"--no-agent", "format", "--no-update", "--storage", cfg.Storage.Type, "--bucket", cfg.Storage.Bucket}
	if cfg.Volume.TrashDays != nil {
		format = append(format, "--trash-days", strconv.Itoa(*cfg.Volume.TrashDays))
	}
	if cfg.Volume.Compression != "" {
		format = append(format, "--compress", cfg.Volume.Compression)
	}
	if cfg.Volume.BlockSizeKiB != nil {
		format = append(format, "--block-size", strconv.Itoa(*cfg.Volume.BlockSizeKiB))
	}
	if cfg.Volume.HashPrefix != nil && *cfg.Volume.HashPrefix {
		format = append(format, "--hash-prefix")
	}
	// config tests a changed object store before it saves it, so a new
	// endpoint for the same bucket reaches an existing filesystem.
	converge := []string{"--storage", cfg.Storage.Type, "--bucket", cfg.Storage.Bucket}
	if cfg.Volume.TrashDays != nil {
		converge = append(converge, "--trash-days", strconv.Itoa(*cfg.Volume.TrashDays))
	}
	// JuiceFS reads the key from the file and the passphrase from the
	// environment, so neither appears on the command line.
	if cfg.Encryption.RSAKeyFile != "" {
		format = append(format, "--encrypt-rsa-key", cfg.Encryption.RSAKeyFile)
		if cfg.Encryption.Algo != "" {
			format = append(format, "--encrypt-algo", cfg.Encryption.Algo)
		}
	}
	if cfg.Volume.CapacityGiB != nil {
		capacity := strconv.FormatInt(*cfg.Volume.CapacityGiB, 10)
		format = append(format, "--capacity", capacity)
		converge = append(converge, "--capacity", capacity)
	}
	if cfg.Volume.Inodes != nil {
		inodes := strconv.FormatInt(*cfg.Volume.Inodes, 10)
		format = append(format, "--inodes", inodes)
		converge = append(converge, "--inodes", inodes)
	}
	// format has no bandwidth options, so config applies them to new and
	// existing filesystems alike.
	if cfg.Volume.UploadLimitMbps != nil {
		converge = append(converge, "--upload-limit", strconv.FormatInt(*cfg.Volume.UploadLimitMbps, 10))
	}
	if cfg.Volume.DownloadLimitMbps != nil {
		converge = append(converge, "--download-limit", strconv.FormatInt(*cfg.Volume.DownloadLimitMbps, 10))
	}
	commands := [][]string{append(format, metaURL, cfg.Volume.Name)}
	update := append([]string{"--no-agent", "config"}, converge...)
	return append(commands, append(update, "--yes", metaURL)), nil
}

// runSequence runs the commands in order and stops at the first failure. A stop
// signal that arrives between two commands stops the sequence before the next
// one starts, so a launcher that was told to stop never begins another step.
func runSequence(runner command.Runner, commands [][]string, env []string, signals <-chan os.Signal) error {
	for i, args := range commands {
		if i > 0 {
			select {
			case sig := <-signals:
				return fmt.Errorf("stopped by %s before juicefs %s", sig, subcommand(args))
			default:
			}
		}
		if err := runner.Run(juicefsBinary, args, env, signals); err != nil {
			if i > 0 {
				return fmt.Errorf("juicefs %s: %w", subcommand(args), err)
			}
			return err
		}
	}
	return nil
}

// subcommand names the juicefs command in args, after any global options.
func subcommand(args []string) string {
	for _, arg := range args {
		if !strings.HasPrefix(arg, "-") {
			return arg
		}
	}
	return ""
}

// juicefsBinary is a variable so that the exec specs can stand in for JuiceFS.
var juicefsBinary = "/var/vcap/packages/juicefs/bin/juicefs"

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

// formatOnly reports whether the configuration sets anything that JuiceFS
// applies only when it creates a filesystem.
func formatOnly(cfg config) bool {
	return cfg.Volume.Compression != "" || cfg.Volume.BlockSizeKiB != nil || cfg.Volume.HashPrefix != nil || cfg.Encryption.RSAKeyFile != ""
}

// defaultEncryptAlgo is the algorithm JuiceFS picks when format has no
// --encrypt-algo.
const defaultEncryptAlgo = "aes256gcm-rsa"

// reportDrift logs one line when a configured setting differs from the one the
// filesystem was formatted with.
func reportDrift(setting, configured, existing string) {
	if configured != existing {
		log.Printf("configured %s %q differs from the existing filesystem's %s %q; the filesystem keeps %q because JuiceFS cannot change %s after format", setting, configured, setting, existing, existing, setting)
	}
}

// reportFormatDrift logs one line for each configured setting that JuiceFS
// applies only at format and that differs from the existing filesystem. A
// format of an existing filesystem ignores these settings, so the log is the
// only sign of the difference. The check is advisory, so a failure to read
// the stored settings is logged and never fails the start.
func reportFormatDrift(runner command.Runner, cfg config, metaURL string, env []string, signals <-chan os.Signal) {
	output, err := runner.Output(juicefsBinary, []string{"--no-agent", "config", metaURL}, env, signals)
	if err != nil {
		log.Printf("cannot compare format settings with the existing filesystem: juicefs config: %v", err)
		return
	}
	var stored struct {
		Compression string
		BlockSize   int
		HashPrefix  bool
		// JuiceFS shows a stored key as "removed", and stores an algorithm
		// even for a filesystem without encryption.
		EncryptKey  string
		EncryptAlgo string
	}
	if err := json.Unmarshal(output, &stored); err != nil {
		log.Printf("cannot compare format settings with the existing filesystem: decode juicefs config output: %v", err)
		return
	}
	if c := cfg.Volume.Compression; c != "" {
		reportDrift("compression", normalizeCompression(c), normalizeCompression(stored.Compression))
	}
	if size := cfg.Volume.BlockSizeKiB; size != nil {
		reportDrift("block size", fmt.Sprintf("%d KiB", *size), fmt.Sprintf("%d KiB", stored.BlockSize))
	}
	if prefix := cfg.Volume.HashPrefix; prefix != nil {
		reportDrift("hash prefix", strconv.FormatBool(*prefix), strconv.FormatBool(stored.HashPrefix))
	}
	if cfg.Encryption.RSAKeyFile != "" {
		configured, existing := cfg.Encryption.Algo, "none"
		if configured == "" {
			configured = defaultEncryptAlgo
		}
		if stored.EncryptKey != "" {
			existing = stored.EncryptAlgo
		}
		reportDrift("encryption", configured, existing)
	}
}

// maxGCThreads caps operator gc runs at the JuiceFS default. gc lists every
// object in the shared bucket and deletes with this many workers, and higher
// counts can exhaust DNS lookups against the object store.
const maxGCThreads = 10

// rotateKeysCommand builds the juicefs config run that replaces the object
// store keys saved in the metadata of an existing filesystem with the
// configured ones. JuiceFS reads the keys from the environment only when
// format creates a filesystem, and config takes new keys only as the
// --access-key, --secret-key, and --session-token flags, with no file or
// standard input alternative. The keys are therefore visible in the process
// list of this VM for the life of this one command. The launcher never logs
// or prints the command, and it masks the access key that config prints when
// it reports the change. config passes the storage and bucket with the keys,
// because it tests the new keys against them before it saves anything, and
// leaves the saved keys in place when that test fails. config always saves
// the secret key and session token, so a repeat run, or a run with unchanged
// keys, saves the same values again.
func rotateKeysCommand(cfg config, metaURL string) []string {
	return []string{"--no-agent", "config",
		"--storage", cfg.Storage.Type, "--bucket", cfg.Storage.Bucket,
		"--access-key", cfg.Storage.AccessKey, "--secret-key", cfg.Storage.SecretKey,
		"--session-token", cfg.Storage.SessionToken, metaURL}
}

// adminCommand builds an operator command against the configured filesystem.
// It allows the read-only status and config views, gc with a bounded thread
// count, dump, which writes the metadata to a file without the secret keys
// because it never passes --keep-secret-key, and rotate-keys, which applies the configured object store keys, so
// operators need not assemble the metadata URL and secrets themselves.
func adminCommand(extra []string, cfg config, metaURL string) ([]string, error) {
	if len(extra) == 0 {
		return nil, fmt.Errorf("admin requires status, config, gc, dump or rotate-keys")
	}
	sub, flags := extra[0], extra[1:]
	args := []string{sub}
	switch sub {
	case "rotate-keys":
		if len(flags) != 0 {
			return nil, fmt.Errorf("admin rotate-keys takes no arguments; it applies the object store keys from the job configuration")
		}
		return rotateKeysCommand(cfg, metaURL), nil
	case "dump":
		if len(flags) != 1 || flags[0] == "" || flags[0] == "-" {
			return nil, fmt.Errorf("admin dump requires one output file path, and it never writes to standard output")
		}
		if !filepath.IsAbs(flags[0]) {
			return nil, fmt.Errorf("admin dump output %q must be an absolute path", flags[0])
		}
		return []string{"--no-agent", "dump", metaURL, flags[0]}, nil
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
		return nil, fmt.Errorf("admin requires status, config, gc, dump or rotate-keys, not %q", sub)
	}
	return append(args, metaURL), nil
}

// prepareDumpOutput creates the dump file and the temporary file that juicefs
// dump writes before it renames it into place, both private to the owner,
// because juicefs creates its own files with the default permissions. It
// refuses to replace a file that already exists. The returned function
// removes both files after a failed dump.
func prepareDumpOutput(path string) (func(), error) {
	out, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		if errors.Is(err, os.ErrExist) {
			return nil, fmt.Errorf("admin dump output %q already exists; choose a new path", path)
		}
		return nil, err
	}
	if err := out.Close(); err != nil {
		_ = os.Remove(path)
		return nil, err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, nil, 0o600); err != nil {
		_ = os.Remove(path)
		return nil, err
	}
	if err := os.Chmod(tmp, 0o600); err != nil {
		_ = os.Remove(path)
		_ = os.Remove(tmp)
		return nil, err
	}
	return func() { _ = os.Remove(path); _ = os.Remove(tmp) }, nil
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

// withVariable sets the variable in env and removes every other copy of it.
// The launcher replaces itself with JuiceFS for a mount, and a Go program such
// as JuiceFS reads the first copy of a repeated variable, so an inherited copy
// would otherwise beat the value that the launcher sets.
func withVariable(env []string, key, value string) []string {
	env = slices.DeleteFunc(env, func(entry string) bool { return strings.HasPrefix(entry, key+"=") })
	return append(env, key+"="+value)
}

// run passes a stop signal on to the JuiceFS command that runs, and stops a
// sequence of commands before the next one. A mount has no command to pass it
// on to, because the launcher replaces itself with JuiceFS, so TERM and INT
// keep their default action there and end the launcher at once until JuiceFS
// takes over this PID.
func run(mode, configPath string, extra ...string) error {
	signals := make(chan os.Signal, 1)
	if mode != "mount" {
		signal.Notify(signals, syscall.SIGTERM, syscall.SIGINT)
		defer signal.Stop(signals)
	}
	runner, flush := runnerFor(mode, os.Stdout, os.Stderr)
	defer flush()
	return runWith(mode, configPath, runner, signals, fuseCheck, extra...)
}

// fuseCheck is a variable so that the specs can act while the launcher checks
// the FUSE device.
var fuseCheck = checkFuse

func checkFuse() error {
	fuse, err := os.OpenFile("/dev/fuse", os.O_RDWR, 0)
	if err != nil {
		return fmt.Errorf("open /dev/fuse: %w", err)
	}
	return fuse.Close()
}

func runWith(mode, configPath string, runner command.Runner, signals <-chan os.Signal, deviceCheck func() error, extra ...string) (runErr error) {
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
		if err := validateBackupMeta(cfg.Volume.BackupMeta); err != nil {
			return err
		}
		if err := validateMetricsAddress(cfg.Volume.MetricsAddress); err != nil {
			return err
		}
		args := []string{"--no-agent", "mount", "--foreground"}
		// An empty subdir mounts the whole volume, so the flag stays off the
		// command line instead of passing an empty value.
		if cfg.Volume.Subdir != "" {
			args = append(args, "--subdir", cfg.Volume.Subdir)
		}
		args = append(args, "--cache-dir", cfg.Volume.CacheDir, "--cache-size", fmt.Sprint(cfg.Volume.CacheSizeMiB), "--backup-meta", strconv.Itoa(cfg.Volume.BackupMeta), "--no-usage-report")
		if cfg.Volume.AllSquash != "" {
			if err := validateSquash(cfg.Volume.AllSquash); err != nil {
				return err
			}
			args = append(args, "--all-squash", cfg.Volume.AllSquash)
		}
		if cfg.Volume.NoBGJob {
			args = append(args, "--no-bgjob")
		}
		if cfg.Volume.MetricsAddress != "" {
			args = append(args, "--metrics", cfg.Volume.MetricsAddress)
		}
		commands = [][]string{append(args, metaURL, cfg.Volume.MountPoint)}
	case "quota":
		if len(extra) != 3 || !strings.HasPrefix(extra[0], "/cf-volumes/") || strings.Contains(extra[0], "..") {
			return fmt.Errorf("quota requires instance path, capacity and inodes")
		}
		commands = [][]string{{"quota", "set", "--path", extra[0], "--capacity", extra[1], "--inodes", extra[2], metaURL}}
	case "admin":
		args, err := adminCommand(extra, cfg, metaURL)
		if err != nil {
			return err
		}
		commands = [][]string{args}
		if extra[0] == "dump" {
			cleanup, err := prepareDumpOutput(extra[1])
			if err != nil {
				return err
			}
			defer func() {
				if runErr != nil {
					cleanup()
				}
			}()
		}
	default:
		return fmt.Errorf("unknown mode %q", mode)
	}
	env, err := storageEnvironment(cfg, os.Environ())
	if err != nil {
		return err
	}
	// Every client of an encrypted filesystem decrypts the stored RSA key with
	// JFS_RSA_PASSPHRASE, so every mode passes it, and an empty one replaces any
	// inherited value. The release owns its default trust roots rather than
	// relying on stemcell files, and a configured CA file replaces them.
	certFile := "/var/vcap/packages/ca-certificates/certs/ca-certificates.crt"
	if cfg.Storage.CACert != "" && cfg.Storage.CAFile != "" {
		certFile = cfg.Storage.CAFile
	} else if cfg.Blobstore.CAFile != "" {
		certFile = cfg.Blobstore.CAFile
	}
	for _, variable := range [][2]string{
		{"META_PASSWORD", cfg.Metadata.Password},
		{"ACCESS_KEY", cfg.Storage.AccessKey},
		{"SECRET_KEY", cfg.Storage.SecretKey},
		{"SESSION_TOKEN", cfg.Storage.SessionToken},
		{"JFS_RSA_PASSPHRASE", cfg.Encryption.Passphrase},
		{"SSL_CERT_FILE", certFile},
		{"SSL_CERT_DIR", "/var/vcap/packages/ca-certificates/no-system-certs"},
	} {
		env = withVariable(env, variable[0], variable[1])
	}
	if mode == "mount" {
		if err := deviceCheck(); err != nil {
			return err
		}
		if cfg.Volume.PidFile != "" {
			if err := recordClient(cfg.Volume.PidFile); err != nil {
				return fmt.Errorf("record the JuiceFS client: %w", err)
			}
		}
	}
	if err := runSequence(runner, commands, env, signals); err != nil {
		// config saves nothing unless every check passes, so a failed run
		// leaves the keys that the filesystem already had.
		if mode == "admin" && extra[0] == "rotate-keys" {
			return fmt.Errorf("rotate-keys failed, so the filesystem keeps its current object store keys: juicefs config: %w", err)
		}
		return err
	}
	if mode == "format" && formatOnly(cfg) {
		reportFormatDrift(runner, cfg, metaURL, env, signals)
	}
	return nil
}

// recordClient writes the PID, start time, and boot id of this process to the
// path, which a mount then hands to JuiceFS through exec. A client whose
// record cannot be written is never started, because nothing could find it
// after its driver died. The record replaces an earlier one in one rename.
func recordClient(path string) error {
	stat, err := os.ReadFile("/proc/self/stat")
	if err != nil {
		return err
	}
	// The command name can hold spaces and parentheses, so the fields that
	// follow it are counted from the last parenthesis. The start time is the
	// 22nd field.
	end := strings.LastIndexByte(string(stat), ')')
	if end < 0 {
		return errors.New("cannot parse /proc/self/stat")
	}
	fields := strings.Fields(string(stat[end+1:]))
	if len(fields) < 20 {
		return errors.New("cannot parse /proc/self/stat")
	}
	boot, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+"-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := fmt.Fprintf(tmp, "%d %s %s\n", os.Getpid(), fields[19], strings.TrimSpace(string(boot))); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Chmod(0644); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

func main() {
	if len(os.Args) < 3 || (os.Args[1] != "format" && os.Args[1] != "mount" && os.Args[1] != "quota" && os.Args[1] != "admin") {
		fmt.Fprintln(os.Stderr, "usage: juicefs-launcher format|mount|quota|admin CONFIG.json [PATH CAPACITY INODES | status|config|gc|dump|rotate-keys ...]")
		os.Exit(2)
	}
	if err := run(os.Args[1], os.Args[2], os.Args[3:]...); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
