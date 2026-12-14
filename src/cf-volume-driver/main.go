package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/cloudfoundry/juicefs-release/src/cf-volume-driver/internal/process"
)

const (
	driverName  = "juicefs-volume-driver"
	launcherBin = "/var/vcap/packages/juicefs-launcher/bin/juicefs-launcher"
)

type volume struct {
	Subdir     string `json:"subdir"`
	Mountpoint string `json:"mountpoint,omitempty"`
	MountCount int    `json:"mount_count,omitempty"`
	cmd        process.Process
	done       chan error
}

type driver struct {
	mu              sync.Mutex
	volumes         map[string]*volume
	statePath       string
	configPath      string
	mountRoot       string
	cacheRoot       string
	baseConfig      map[string]any
	stop            chan struct{}
	processes       process.Factory
	mounts          process.Mounts
	shutdownTimeout time.Duration
}

type createRequest struct {
	Name string         `json:"Name"`
	Opts map[string]any `json:"Opts"`
}

type nameRequest struct {
	Name string `json:"Name"`
}

type mountResponse struct {
	Err        string `json:"Err"`
	Mountpoint string `json:"Mountpoint,omitempty"`
}

type errorResponse struct {
	Err string `json:"Err"`
}

type activateResponse struct {
	Implements []string `json:"Implements"`
}

type volumeInfo struct {
	Name       string `json:"Name"`
	Mountpoint string `json:"Mountpoint,omitempty"`
	MountCount int    `json:"MountCount,omitempty"`
}

type listResponse struct {
	Err     string       `json:"Err"`
	Volumes []volumeInfo `json:"Volumes"`
}

type getResponse struct {
	Err    string     `json:"Err"`
	Volume volumeInfo `json:"Volume"`
}

func main() {
	baseConfigPath := os.Getenv("JUICEFS_DRIVER_CONFIG")
	if len(os.Args) == 5 && os.Args[1] == "--mount" {
		if err := mountWithOverrides(os.Args[2], os.Args[3], os.Args[4]); err != nil {
			log.Fatal(err)
		}
		return
	}
	if len(os.Args) != 1 {
		log.Fatalf("usage: cf-volume-driver [--mount CONFIG.json MOUNTPOINT CACHEDIR]")
	}
	if baseConfigPath == "" {
		baseConfigPath = "/var/vcap/jobs/juicefs-volume-driver/config/config.json"
	}
	d, err := configuredDriver(baseConfigPath, "/var/vcap/data/juicefs-volume-driver/state.json")
	if err != nil {
		log.Fatal(err)
	}
	if err := d.load(); err != nil {
		log.Fatal("restore driver state:", err)
	}
	if err := d.register(); err != nil {
		log.Fatal("register driver:", err)
	}
	if err := d.recoverMounts(); err != nil {
		log.Fatal("recover mounts:", err)
	}
	mux := d.routes()

	server := &http.Server{Addr: driverAddr(), Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	serverErr := make(chan error, 1)
	go func() { serverErr <- server.ListenAndServe() }()
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, syscall.SIGTERM, syscall.SIGINT)
	select {
	case err = <-serverErr:
		if !errors.Is(err, http.ErrServerClosed) {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
	case <-signals:
		close(d.stop)
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		_ = server.Shutdown(ctx)
		cancel()
	}
	d.unmountAll()
}

func configuredDriver(configPath, statePath string) (*driver, error) {
	contents, err := os.ReadFile(configPath)
	if err != nil {
		return nil, fmt.Errorf("read driver config: %w", err)
	}
	var cfg map[string]any
	if err = json.Unmarshal(contents, &cfg); err != nil {
		return nil, fmt.Errorf("parse driver config: %w", err)
	}
	volumeConfig, ok := cfg["volume"].(map[string]any)
	if !ok {
		return nil, errors.New("driver config has no volume object")
	}
	mountRoot, _ := volumeConfig["mountPoint"].(string)
	cacheRoot, _ := volumeConfig["cacheDir"].(string)
	if mountRoot == "" || cacheRoot == "" {
		return nil, errors.New("driver mount and cache paths are required")
	}
	return &driver{volumes: map[string]*volume{}, statePath: statePath, configPath: configPath, mountRoot: mountRoot, cacheRoot: cacheRoot, baseConfig: cfg, stop: make(chan struct{})}, nil
}

func (d *driver) routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /Plugin.Activate", func(w http.ResponseWriter, _ *http.Request) {
		write(w, activateResponse{Implements: []string{"VolumeDriver"}})
	})
	mux.HandleFunc("POST /VolumeDriver.Create", d.handleCreate)
	mux.HandleFunc("POST /VolumeDriver.Remove", d.handleRemove)
	mux.HandleFunc("POST /VolumeDriver.Mount", d.handleMount)
	mux.HandleFunc("POST /VolumeDriver.Unmount", d.handleUnmount)
	mux.HandleFunc("POST /VolumeDriver.Get", d.handleGet)
	mux.HandleFunc("POST /VolumeDriver.Path", d.handlePath)
	mux.HandleFunc("POST /VolumeDriver.List", d.handleList)
	mux.HandleFunc("POST /VolumeDriver.Capabilities", func(w http.ResponseWriter, _ *http.Request) {
		write(w, map[string]any{"Capabilities": map[string]string{"Scope": "local"}})
	})

	return mux
}

func mountWithOverrides(configPath, mountpoint, cacheDir string) error {
	path, cleanup, err := writeMountOverride(configPath, mountpoint, cacheDir)
	if err != nil {
		return err
	}
	defer cleanup()
	return runJuiceFSMount(path)
}

func writeMountOverride(configPath, mountpoint, cacheDir string) (string, func(), error) {
	contents, err := os.ReadFile(configPath)
	if err != nil {
		return "", nil, err
	}
	var config map[string]any
	if err := json.Unmarshal(contents, &config); err != nil {
		return "", nil, err
	}
	volumeConfig, ok := config["volume"].(map[string]any)
	if !ok {
		return "", nil, errors.New("mount config has no volume object")
	}
	volumeConfig["mountPoint"], volumeConfig["cacheDir"] = mountpoint, cacheDir
	encoded, err := json.Marshal(config)
	if err != nil {
		return "", nil, err
	}
	tmp, err := os.CreateTemp("", "juicefs-mount-*.json")
	if err != nil {
		return "", nil, err
	}
	if _, err := tmp.Write(encoded); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmp.Name())
		return "", nil, err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmp.Name())
		return "", nil, err
	}
	return tmp.Name(), func() { _ = os.Remove(tmp.Name()) }, nil
}

func runJuiceFSMount(configPath string) error {
	cmd := exec.Command(launcherBin, "mount", configPath)
	cmd.Env = os.Environ()
	return runCommandUntilSignal(cmd)
}

func runCommandUntilSignal(cmd *exec.Cmd) error {
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	if err := cmd.Start(); err != nil {
		return err
	}
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, syscall.SIGTERM, syscall.SIGINT)
	defer signal.Stop(signals)
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		return err
	case sig := <-signals:
		_ = cmd.Process.Signal(sig)
		return <-done
	}
}

// driverAddr returns the address the driver listens on. The same address is
// published to Diego so that both always agree.
func driverAddr() string {
	if addr := os.Getenv("JUICEFS_DRIVER_ADDR"); addr != "" {
		return addr
	}
	return "127.0.0.1:7591"
}

func (d *driver) register() error {
	return registerDriver("/var/vcap/data/voldrivers")
}

func registerDriver(dir string) error {
	if err := os.MkdirAll(dir, 0755); err != nil {
		return err
	}
	addr := "http://" + driverAddr()
	spec, err := json.Marshal(map[string]any{"Name": driverName, "Addr": addr, "UniqueVolumeIds": false})
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(dir, driverName+".json"), spec, 0644); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, driverName+".spec"), []byte(addr), 0644)
}

func (d *driver) load() error {
	if err := os.MkdirAll(filepath.Dir(d.statePath), 0750); err != nil {
		return err
	}
	contents, err := os.ReadFile(d.statePath)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var persisted map[string]string
	if err := json.Unmarshal(contents, &persisted); err != nil {
		return err
	}
	for id, subdir := range persisted {
		if !validID(id) || !validSubdir(subdir, id) {
			continue
		}
		d.volumes[id] = &volume{Subdir: subdir}
	}
	return nil
}

func (d *driver) recoverMounts() error {
	for id, v := range d.volumes {
		mounted, err := d.mountSystem().Mounted(filepath.Join(d.mountRoot, id))
		if err != nil {
			return err
		}
		if mounted {
			// A cell reboot or driver restart may leave mountinfo state while the
			// old process is gone. Do not invent a live refcount; future Mount
			// calls below will create a fresh foreground client after cleanup.
			if err := d.mountSystem().Unmount(filepath.Join(d.mountRoot, id)); err != nil {
				return fmt.Errorf("recover stale JuiceFS mount %s: %w", id, err)
			}
		}
		v.MountCount = 0
		v.Mountpoint = ""
	}
	return d.save()
}

func (d *driver) save() error {
	if err := os.MkdirAll(filepath.Dir(d.statePath), 0750); err != nil {
		return err
	}
	persisted := make(map[string]string, len(d.volumes))
	for id, v := range d.volumes {
		persisted[id] = v.Subdir
	}
	contents, err := json.Marshal(persisted)
	if err != nil {
		return err
	}
	tmp := d.statePath + ".tmp"
	if err := os.WriteFile(tmp, contents, 0600); err != nil {
		return err
	}
	return os.Rename(tmp, d.statePath)
}

func (d *driver) handleCreate(w http.ResponseWriter, r *http.Request) {
	var req createRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || !validID(req.Name) {
		write(w, errorResponse{Err: "invalid volume id"})
		return
	}
	subdir, ok := req.Opts["subdir"].(string)
	if !ok || !validSubdir(subdir, req.Name) {
		write(w, errorResponse{Err: "mount_config must contain a subdir matching the volume id"})
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if existing := d.volumes[req.Name]; existing != nil && existing.Subdir != subdir {
		write(w, errorResponse{Err: "volume id already has different configuration"})
		return
	}
	if d.volumes[req.Name] == nil {
		d.volumes[req.Name] = &volume{Subdir: subdir}
	}
	if err := d.save(); err != nil {
		write(w, errorResponse{Err: err.Error()})
		return
	}
	write(w, errorResponse{})
}

func (d *driver) handleMount(w http.ResponseWriter, r *http.Request) {
	var req nameRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || !validID(req.Name) {
		write(w, mountResponse{Err: "invalid volume id"})
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	v := d.volumes[req.Name]
	if v == nil {
		write(w, mountResponse{Err: "volume must be created before it is mounted"})
		return
	}
	if v.MountCount > 0 && v.cmd == nil {
		write(w, mountResponse{Err: "volume has positive reference count but no mount process; unmount before retrying"})
		return
	}
	if v.MountCount > 0 && v.cmd != nil {
		select {
		case err := <-v.done:
			v.cmd = nil
			v.done = nil
			if err != nil {
				write(w, mountResponse{Err: fmt.Sprintf("previous mount exited: %v", err)})
				return
			}
		default:
			v.MountCount++
			if err := d.save(); err != nil {
				v.MountCount--
				write(w, mountResponse{Err: err.Error()})
				return
			}
			write(w, mountResponse{Mountpoint: v.Mountpoint})
			return
		}
	}

	mountpoint := filepath.Join(d.mountRoot, req.Name)
	cache := filepath.Join(d.cacheRoot, req.Name)
	if err := os.MkdirAll(mountpoint, 0755); err != nil {
		write(w, mountResponse{Err: err.Error()})
		return
	}
	if err := os.MkdirAll(cache, 0700); err != nil {
		write(w, mountResponse{Err: err.Error()})
		return
	}
	if err := d.writeMountConfig(req.Name, v.Subdir, mountpoint, cache); err != nil {
		write(w, mountResponse{Err: err.Error()})
		return
	}
	configPath, cleanupConfig, err := writeMountOverride(filepath.Join(d.mountRoot, req.Name+".json"), mountpoint, cache)
	if err != nil {
		write(w, mountResponse{Err: err.Error()})
		return
	}
	factory := d.processes
	if factory == nil {
		factory = process.FactoryImpl{}
	}
	cmd := factory.New(launcherBin, "mount", configPath)
	if err := cmd.Start(); err != nil {
		cleanupConfig()
		write(w, mountResponse{Err: err.Error()})
		return
	}
	v.cmd = cmd
	v.done = make(chan error, 1)
	go func(done chan error) {
		done <- cmd.Wait()
		cleanupConfig()
	}(v.done)
	if err := d.waitMounted(mountpoint, v.done, 15*time.Second); err != nil {
		_ = cmd.Signal(syscall.SIGTERM)
		write(w, mountResponse{Err: err.Error()})
		return
	}
	v.Mountpoint, v.MountCount = mountpoint, 1
	if err := d.save(); err != nil {
		_ = cmd.Signal(syscall.SIGTERM)
		v.MountCount = 0
		write(w, mountResponse{Err: err.Error()})
		return
	}
	write(w, mountResponse{Mountpoint: mountpoint})
}

func (d *driver) handleUnmount(w http.ResponseWriter, r *http.Request) {
	var req nameRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || !validID(req.Name) {
		write(w, errorResponse{Err: "invalid volume id"})
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	v := d.volumes[req.Name]
	if v == nil {
		write(w, errorResponse{})
		return
	}
	if v.MountCount <= 0 {
		write(w, errorResponse{})
		return
	}
	if v.MountCount > 1 {
		v.MountCount--
		if err := d.save(); err != nil {
			v.MountCount++
			write(w, errorResponse{Err: err.Error()})
			return
		}
		write(w, errorResponse{})
		return
	}
	d.stopMount(v)
	if err := d.save(); err != nil {
		write(w, errorResponse{Err: err.Error()})
		return
	}
	write(w, errorResponse{})
}

func (d *driver) handleRemove(w http.ResponseWriter, r *http.Request) {
	var req nameRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || !validID(req.Name) {
		write(w, errorResponse{Err: "invalid volume id"})
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	v := d.volumes[req.Name]
	if v == nil {
		write(w, errorResponse{})
		return
	}
	if v.MountCount > 0 {
		write(w, errorResponse{Err: "cannot remove a mounted volume"})
		return
	}
	delete(d.volumes, req.Name)
	if err := d.save(); err != nil {
		d.volumes[req.Name] = v
		write(w, errorResponse{Err: err.Error()})
		return
	}
	write(w, errorResponse{})
}

// unmountAll stops every mount at once, so a driver shutdown takes at most one
// process shutdown timeout however many volumes the cell has mounted.
func (d *driver) unmountAll() {
	d.mu.Lock()
	defer d.mu.Unlock()
	var stopping sync.WaitGroup
	for _, v := range d.volumes {
		if v.cmd != nil {
			stopping.Go(func() { d.stopMount(v) })
		}
	}
	stopping.Wait()
	_ = d.save()
}

// stopMount asks the mount process to exit, kills it after the process
// shutdown timeout, and clears the volume's mount state. The caller holds d.mu.
func (d *driver) stopMount(v *volume) {
	if v.cmd != nil {
		_ = v.cmd.Signal(syscall.SIGTERM)
		select {
		case <-v.done:
		case <-time.After(d.processShutdownTimeout()):
			_ = v.cmd.Kill()
			<-v.done
		}
	}
	v.cmd, v.done, v.MountCount, v.Mountpoint = nil, nil, 0, ""
}

func (d *driver) handleGet(w http.ResponseWriter, r *http.Request) {
	var req nameRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || !validID(req.Name) {
		write(w, getResponse{Err: "invalid volume id"})
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	v := d.volumes[req.Name]
	if v == nil {
		write(w, getResponse{Err: "volume not found"})
		return
	}
	write(w, getResponse{Volume: volumeInfo{Name: req.Name, Mountpoint: v.Mountpoint, MountCount: v.MountCount}})
}

func (d *driver) handlePath(w http.ResponseWriter, r *http.Request) {
	var req nameRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || !validID(req.Name) {
		write(w, mountResponse{Err: "invalid volume id"})
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	v := d.volumes[req.Name]
	if v == nil || v.Mountpoint == "" {
		write(w, mountResponse{Err: "volume is not mounted"})
		return
	}
	write(w, mountResponse{Mountpoint: v.Mountpoint})
}

func (d *driver) handleList(w http.ResponseWriter, _ *http.Request) {
	d.mu.Lock()
	defer d.mu.Unlock()
	resp := listResponse{Volumes: []volumeInfo{}}
	for id, v := range d.volumes {
		resp.Volumes = append(resp.Volumes, volumeInfo{Name: id, Mountpoint: v.Mountpoint, MountCount: v.MountCount})
	}
	write(w, resp)
}

func (d *driver) writeMountConfig(id, subdir, mountpoint, cache string) error {
	if err := os.MkdirAll(d.mountRoot, 0750); err != nil {
		return err
	}
	config := make(map[string]any, len(d.baseConfig))
	for key, value := range d.baseConfig {
		config[key] = value
	}
	baseVolumeConfig, ok := d.baseConfig["volume"].(map[string]any)
	if !ok {
		return errors.New("base JuiceFS config has no volume object")
	}
	volumeConfig := make(map[string]any, len(baseVolumeConfig))
	for key, value := range baseVolumeConfig {
		volumeConfig[key] = value
	}
	config["volume"] = volumeConfig
	volumeConfig["subdir"] = subdir
	volumeConfig["mountPoint"] = mountpoint
	volumeConfig["cacheDir"] = cache
	path := filepath.Join(d.mountRoot, id+".json")
	encoded, err := json.Marshal(config)
	if err != nil {
		return err
	}
	return os.WriteFile(path, encoded, 0600)
}

type hostMounts struct{}

func (d *driver) processShutdownTimeout() time.Duration {
	if d.shutdownTimeout > 0 {
		return d.shutdownTimeout
	}
	return 30 * time.Second
}

func (hostMounts) Mounted(path string) (bool, error) { return isMounted(path) }
func (hostMounts) Unmount(path string) error         { return syscall.Unmount(path, syscall.MNT_DETACH) }

func (d *driver) mountSystem() process.Mounts {
	if d.mounts != nil {
		return d.mounts
	}
	return hostMounts{}
}

func (d *driver) waitMounted(mountpoint string, done <-chan error, timeout time.Duration) error {
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for {
		mounted, err := d.mountSystem().Mounted(mountpoint)
		if err != nil {
			return err
		}
		if mounted {
			return nil
		}
		select {
		case <-d.stop:
			return errors.New("driver shutting down")
		case err := <-done:
			if err == nil {
				return errors.New("JuiceFS mount process exited before mounting")
			}
			return fmt.Errorf("JuiceFS mount failed: %w", err)
		case <-deadline.C:
			return errors.New("timed out waiting for JuiceFS mount")
		case <-ticker.C:
		}
	}
}

func isMounted(mountpoint string) (bool, error) {
	contents, err := os.ReadFile("/proc/self/mountinfo")
	if err != nil {
		return false, err
	}
	for _, line := range strings.Split(string(contents), "\n") {
		fields := strings.Fields(line)
		if len(fields) > 4 && fields[4] == mountpoint {
			return true, nil
		}
	}
	return false, nil
}

func validID(id string) bool {
	if len(id) != 36 {
		return false
	}
	for i, r := range id {
		if i == 8 || i == 13 || i == 18 || i == 23 {
			if r != '-' {
				return false
			}
			continue
		}
		if !((r >= '0' && r <= '9') || (r >= 'a' && r <= 'f') || (r >= 'A' && r <= 'F')) {
			return false
		}
	}
	return true
}

func validSubdir(subdir, id string) bool {
	return subdir == "/cf-volumes/"+id
}

func write(w http.ResponseWriter, value any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(value)
}
