// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

package main

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/tailscale/ostopia"
	"github.com/tailscale/ostopia/image"
	"github.com/tailscale/ostopia/oci"
	"github.com/tailscale/ostopia/vmboot"
	"github.com/tailscale/ostopia/vmm/qemu"
	"golang.org/x/crypto/ssh"
	"golang.org/x/net/websocket"
)

//go:embed web_ui.html
var webUIHTML []byte

func runWeb(reg *ostopia.Registry, args []string) error {
	fs := flag.NewFlagSet("ostopia web", flag.ContinueOnError)
	var (
		listenAddr  = fs.String("listen", "127.0.0.1:8080", "HTTP listen address (e.g. 127.0.0.1:8080 or :8080)")
		outputRoot  = fs.String("output-root", "", "output root directory for local built images (default ./output)")
		version     = fs.String("version", string(image.VersionStable), "image channel/version: stable, unstable, or exact local version dir")
		repoPrefix  = fs.String("repo-prefix", oci.DefaultRepoPrefix, "OCI repository prefix used when booting remote images")
		remoteOnly  = fs.Bool("remote", false, "boot directly from GHCR even if a local build exists under --output-root")
		timeout     = fs.Duration("timeout", 10*time.Minute, "boot-to-SSH timeout per VM")
		qemuBin     = fs.String("qemu-bin", "", "override qemu-system-* binary path")
		thvBin      = fs.String("thv-bin", "", "override thv binary path")
		firmwareDir = fs.String("firmware-dir", "", "directory containing VMM firmware blobs")
		ociCacheDir = fs.String("oci-cache", "", "local cache directory for lazy OCI disk blocks (default ~/.cache/ostopia-oci)")
		username    = fs.String("username", "", "optional OCI registry username (for private repos)")
		password    = fs.String("password", "", "optional OCI registry password/token (for private repos)")
	)
	if err := fs.Parse(args); err != nil {
		return err
	}

	outRoot := *outputRoot
	if outRoot == "" {
		if wd, err := os.Getwd(); err == nil {
			outRoot = filepath.Join(wd, "output")
		}
	}

	srv := &webServer{
		reg:         reg,
		outRoot:     outRoot,
		version:     image.Version(*version),
		repoPrefix:  *repoPrefix,
		remoteOnly:  *remoteOnly,
		timeout:     *timeout,
		qemuBin:     *qemuBin,
		thvBin:      *thvBin,
		firmwareDir: *firmwareDir,
		ociCacheDir: *ociCacheDir,
		ociClient:   ociClientFromFlags(*username, *password, false),
		vms:         make(map[string]*webVM),
	}

	ln, err := net.Listen("tcp", *listenAddr)
	if err != nil {
		return fmt.Errorf("listening on %s: %w", *listenAddr, err)
	}
	defer ln.Close()

	httpSrv := &http.Server{
		Handler:           srv.routes(),
		ReadHeaderTimeout: 10 * time.Second,
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	go func() {
		<-ctx.Done()
		fmt.Fprintf(os.Stderr, "\n==> Shutting down OStopia web playground and active VMs...\n")
		srv.closeAllVMs()
		shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = httpSrv.Shutdown(shutCtx)
	}()

	displayAddr := ln.Addr().String()
	if strings.HasPrefix(displayAddr, "[::]:") {
		displayAddr = "127.0.0.1:" + strings.TrimPrefix(displayAddr, "[::]:")
	} else if strings.HasPrefix(displayAddr, "0.0.0.0:") {
		displayAddr = "127.0.0.1:" + strings.TrimPrefix(displayAddr, "0.0.0.0:")
	}
	fmt.Fprintf(os.Stderr, "==> OStopia Web Playground listening on http://%s/ (host: %s/%s)\n", displayAddr, runtime.GOOS, runtime.GOARCH)
	fmt.Fprintf(os.Stderr, "    Press Ctrl-C to stop the server and shut down all active VMs.\n")

	if err := httpSrv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

type webCatalogItem struct {
	ID         string   `json:"id"`
	OS         string   `json:"os"`
	Distro     string   `json:"distro,omitempty"`
	Version    string   `json:"version,omitempty"`
	Arch       string   `json:"arch"`
	Desc       string   `json:"desc"`
	Aliases    []string `json:"aliases,omitempty"`
	Emulated   bool     `json:"emulated"`
	Local      bool     `json:"local"`
	OCIRef     string   `json:"ociRef,omitempty"`
	Desktop    bool     `json:"desktop"`
	HasDisplay bool     `json:"hasDisplay"`
	HasSerial  bool     `json:"hasSerial"`
}

type webCatalogResponse struct {
	HostOS   string           `json:"hostOS"`
	HostArch string           `json:"hostArch"`
	Items    []webCatalogItem `json:"items"`
}

type webVMInfo struct {
	ID           string `json:"id"`
	ImageID      string `json:"imageID"`
	Arch         string `json:"arch"`
	Emulated     bool   `json:"emulated"`
	GUI          bool   `json:"gui"`
	HasDisplay   bool   `json:"hasDisplay"`
	HasSerial    bool   `json:"hasSerial"`
	State        string `json:"state"` // "booting", "ready", "error", "stopping"
	Phase        string `json:"phase"`
	BootProgress int    `json:"bootProgress,omitempty"`
	Error        string `json:"error,omitempty"`
	OCIStats     string `json:"ociStats,omitempty"`
	SSHPort      int    `json:"sshPort,omitempty"`
	SSHUser      string `json:"sshUser,omitempty"`
	SSHPassword  string `json:"sshPassword,omitempty"`
	VNCPassword  string `json:"vncPassword,omitempty"`
	BootToSSHMs  int64  `json:"bootToSSHMs,omitempty"`
	VNCReady     bool   `json:"vncReady"`
	CreatedAt    int64  `json:"createdAt"`
}

type webSSEEvent struct {
	Type string
	Data []byte
}

type webVM struct {
	id         string
	imageID    string
	arch       string
	emulated   bool
	gui        bool
	hasDisplay bool
	hasSerial  bool
	createdAt  int64

	vncSockDir string
	vncNetwork string // "unix" or "tcp"
	vncAddr    string

	bootCtx    context.Context
	cancelBoot context.CancelFunc
	doneCh     chan struct{}

	mu       sync.Mutex
	state    string
	phase    string
	bootPct  int
	errMsg   string
	ociStats string
	sshPort  int
	sshUser  string
	sshPass  string
	vncPass  string
	bootMs   int64
	vncReady bool
	lazy     *oci.LazyDisk
	running  *vmboot.RunningVM
	closed   bool

	serialLines []string
	subs        map[chan webSSEEvent]struct{}
}

type webServer struct {
	reg         *ostopia.Registry
	outRoot     string
	version     image.Version
	repoPrefix  string
	remoteOnly  bool
	timeout     time.Duration
	qemuBin     string
	thvBin      string
	firmwareDir string
	ociCacheDir string
	ociClient   *oci.Client

	nextID atomic.Uint64

	mu    sync.Mutex
	order []string
	vms   map[string]*webVM
}

func (s *webServer) routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/", s.handleIndex)
	mux.HandleFunc("/api/catalog", s.handleCatalog)
	mux.HandleFunc("/api/vms", s.handleVMs)
	mux.HandleFunc("/api/vms/", s.handleVMSubpath)
	return mux
}

func (s *webServer) handleIndex(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(webUIHTML)
}

func (s *webServer) handleCatalog(w http.ResponseWriter, r *http.Request) {
	if r.Method != "GET" {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	items := buildWebCatalog(s.reg, s.outRoot, s.repoPrefix, s.version, s.remoteOnly, runtime.GOARCH, isArchEmulatedOnHost)
	writeJSON(w, http.StatusOK, webCatalogResponse{
		HostOS:   runtime.GOOS,
		HostArch: runtime.GOARCH,
		Items:    items,
	})
}

func isArchEmulatedOnHost(arch string) bool {
	if runtime.GOOS == "windows" && runtime.GOARCH == "amd64" && (arch == "amd64" || arch == "386") {
		return false
	}
	_, machine, _ := qemu.BootDefaultsForArch(arch)
	return strings.Contains(machine, "accel=tcg")
}

// buildWebCatalog returns bootable images for the web playground, filtering out
// a foreign paired architecture (amd64 vs arm64) whenever a native-arch image
// exists for the same (OS, Distro, Version), while always keeping exotic
// architectures such as s390x, 386, and ppc64.
func buildWebCatalog(
	reg *ostopia.Registry,
	outRoot, repoPrefix string,
	ver image.Version,
	remoteOnly bool,
	hostArch string,
	emulatedFn func(arch string) bool,
) []webCatalogItem {
	type groupKey struct {
		OS      string
		Distro  string
		Version string
	}

	ch := image.ChannelStable
	if ver == image.VersionUnstable {
		ch = image.ChannelUnstable
	}

	var candidates []webCatalogItem
	hasNative := make(map[groupKey]bool)
	for _, b := range reg.Matching(image.Filter{}) {
		spec := b.Spec()
		diskSpec := vmboot.DiskImageSpec(spec)
		local := false
		if !remoteOnly && outRoot != "" {
			if _, err := image.ResolveVersion(outRoot, diskSpec, ver); err == nil {
				local = true
			}
		}
		pub := isPublicGHCRImage(diskSpec)
		if !local && !pub {
			continue
		}
		var ociRef string
		if pub {
			if refs, err := oci.RefsForSpec(repoPrefix, diskSpec, "", ch); err == nil {
				ociRef = refs.Arch.String()
			}
		}
		if spec.OS == "macos" && (runtime.GOOS != "darwin" || runtime.GOARCH != "arm64") {
			continue
		}
		if spec.Arch == hostArch {
			hasNative[groupKey{spec.OS, spec.Distro, spec.Version}] = true
		}
		prof, _ := vmboot.ProfileFor(spec)
		desktop := prof.Desktop
		hasDisplay := spec.Arch != "s390x" && spec.Arch != "ppc64" && spec.Arch != "riscv64"
		candidates = append(candidates, webCatalogItem{
			ID:         spec.ID(),
			OS:         spec.OS,
			Distro:     spec.Distro,
			Version:    spec.Version,
			Arch:       spec.Arch,
			Desc:       b.Desc(),
			Aliases:    b.Aliases(),
			Emulated:   emulatedFn(spec.Arch),
			Local:      local,
			OCIRef:     ociRef,
			Desktop:    desktop,
			HasDisplay: hasDisplay,
			HasSerial:  !prof.NoSerial,
		})
	}

	oppositePaired := ""
	switch hostArch {
	case "arm64":
		oppositePaired = "amd64"
	case "amd64":
		oppositePaired = "arm64"
	}

	items := make([]webCatalogItem, 0, len(candidates))
	for _, c := range candidates {
		if oppositePaired != "" && c.Arch == oppositePaired && hasNative[groupKey{c.OS, c.Distro, c.Version}] {
			continue
		}
		items = append(items, c)
	}

	sort.Slice(items, func(i, j int) bool {
		if items[i].Emulated != items[j].Emulated {
			return !items[i].Emulated
		}
		if items[i].Desktop != items[j].Desktop {
			return items[i].Desktop
		}
		return items[i].ID < items[j].ID
	})
	return items
}

func (s *webServer) handleVMs(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case "GET":
		s.mu.Lock()
		list := make([]webVMInfo, 0, len(s.order))
		for _, id := range s.order {
			if vm, ok := s.vms[id]; ok {
				list = append(list, vm.info())
			}
		}
		s.mu.Unlock()
		writeJSON(w, http.StatusOK, list)

	case "POST":
		var req struct {
			Image string `json:"image"`
			GUI   *bool  `json:"gui"`
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
			http.Error(w, fmt.Sprintf("invalid JSON: %v", err), http.StatusBadRequest)
			return
		}
		wantGUI := true
		if req.GUI != nil {
			wantGUI = *req.GUI
		}
		vm, err := s.startVM(strings.TrimSpace(req.Image), wantGUI)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		writeJSON(w, http.StatusCreated, vm.info())

	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func (s *webServer) handleVMSubpath(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, "/api/vms/")
	id, sub, hasSub := strings.Cut(rest, "/")
	if id == "" {
		http.NotFound(w, r)
		return
	}

	if !hasSub {
		switch r.Method {
		case "GET":
			vm := s.getVM(id)
			if vm == nil {
				http.NotFound(w, r)
				return
			}
			writeJSON(w, http.StatusOK, vm.info())
		case "DELETE":
			vm := s.removeVM(id)
			if vm == nil {
				http.NotFound(w, r)
				return
			}
			go vm.shutdown()
			writeJSON(w, http.StatusOK, map[string]string{"status": "stopping", "id": id})
		default:
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		}
		return
	}

	vm := s.getVM(id)
	if vm == nil {
		http.NotFound(w, r)
		return
	}

	switch sub {
	case "events":
		if r.Method != "GET" {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		s.serveVMEvents(w, r, vm)
	case "vnc":
		s.serveVMVNC(w, r, vm)
	case "ssh":
		s.serveVMSSH(w, r, vm)
	default:
		http.NotFound(w, r)
	}
}

func (s *webServer) getVM(id string) *webVM {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.vms[id]
}

func (s *webServer) removeVM(id string) *webVM {
	s.mu.Lock()
	defer s.mu.Unlock()
	vm, ok := s.vms[id]
	if !ok {
		return nil
	}
	delete(s.vms, id)
	for i, oid := range s.order {
		if oid == id {
			s.order = append(s.order[:i], s.order[i+1:]...)
			break
		}
	}
	return vm
}

func (s *webServer) closeAllVMs() {
	s.mu.Lock()
	vms := make([]*webVM, 0, len(s.vms))
	for _, vm := range s.vms {
		vms = append(vms, vm)
	}
	s.vms = make(map[string]*webVM)
	s.order = nil
	s.mu.Unlock()

	var wg sync.WaitGroup
	for _, vm := range vms {
		wg.Add(1)
		go func(v *webVM) {
			defer wg.Done()
			v.shutdown()
		}(vm)
	}
	wg.Wait()
}

func (s *webServer) startVM(imageArg string, wantGUI bool) (*webVM, error) {
	if imageArg == "" {
		return nil, errors.New("missing image field")
	}

	var (
		target     vmboot.BootTarget
		spec       image.Spec
		hasSpec    bool
		imageID    string
		arch       string
		vncPass    string
		hasDisplay = true
		hasSerial  = true
	)
	if oci.IsRef(imageArg) {
		target.OCIRef = imageArg
		imageID = imageArg
	} else {
		b := s.reg.Lookup(imageArg)
		if b == nil {
			return nil, fmt.Errorf("unknown image %q", imageArg)
		}
		spec = b.Spec()
		hasSpec = true
		imageID = spec.ID()
		arch = spec.Arch
		hasDisplay = spec.Arch != "s390x" && spec.Arch != "ppc64" && spec.Arch != "riscv64"
		if prof, ok := vmboot.ProfileFor(spec); ok {
			vncPass = prof.VNCPassword
			hasSerial = !prof.NoSerial
			if prof.NoSSH {
				// Guests without an SSH server (such as FreeDOS) always open
				// their interactive VNC display in the playground.
				wantGUI = true
			}
		}

		diskSpec := vmboot.DiskImageSpec(spec)
		target.Spec = spec
		if !s.remoteOnly {
			if img, err := image.ResolveVersion(s.outRoot, diskSpec, s.version); err == nil {
				target.ImageDir = filepath.Dir(img.Disk)
			}
		}
		if target.ImageDir == "" && !isPublicGHCRImage(diskSpec) {
			return nil, fmt.Errorf("%s is not published on public GHCR and has no local build", spec.ID())
		}
	}

	enableGUI := wantGUI && hasDisplay
	var vncSockDir, vncNetwork, vncAddr string
	if enableGUI {
		if runtime.GOOS == "windows" {
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				return nil, fmt.Errorf("allocating VNC TCP port: %w", err)
			}
			vncNetwork = "tcp"
			vncAddr = ln.Addr().String()
			_ = ln.Close()
		} else {
			dir, err := shortWebTempDir("ostopia-web-vnc-")
			if err != nil {
				return nil, fmt.Errorf("creating VNC socket dir: %w", err)
			}
			vncSockDir = dir
			vncNetwork = "unix"
			vncAddr = filepath.Join(dir, "vnc.sock")
		}
	}

	id := fmt.Sprintf("vm-%d", s.nextID.Add(1))
	bootCtx, cancelBoot := context.WithCancel(context.Background())

	vm := &webVM{
		id:         id,
		imageID:    imageID,
		arch:       arch,
		emulated:   arch != "" && isArchEmulatedOnHost(arch),
		gui:        enableGUI,
		hasDisplay: hasDisplay,
		hasSerial:  hasSerial,
		createdAt:  time.Now().UnixMilli(),
		vncSockDir: vncSockDir,
		vncNetwork: vncNetwork,
		vncAddr:    vncAddr,
		vncPass:    vncPass,
		bootCtx:    bootCtx,
		cancelBoot: cancelBoot,
		doneCh:     make(chan struct{}),
		state:      "booting",
		phase:      "starting...",
		subs:       make(map[chan webSSEEvent]struct{}),
	}

	s.mu.Lock()
	s.vms[id] = vm
	s.order = append(s.order, id)
	s.mu.Unlock()

	go s.runVMLifecycle(vm, target, spec, hasSpec)
	return vm, nil
}

// resolveWebOCIRef selects the OCI ref to boot for spec. When ver is stable
// (the default), it prefers the stable per-arch tag and automatically falls
// back to the unstable per-arch tag if no stable build exists yet.
func resolveWebOCIRef(
	ctx context.Context,
	repoPrefix string,
	spec image.Spec,
	ver image.Version,
	existsFn func(ctx context.Context, refStr string) (bool, error),
) (string, image.Channel, error) {
	diskSpec := vmboot.DiskImageSpec(spec)
	if ver == image.VersionUnstable {
		refs, err := oci.RefsForSpec(repoPrefix, diskSpec, "", image.ChannelUnstable)
		if err != nil {
			return "", "", err
		}
		return refs.Arch.String(), image.ChannelUnstable, nil
	}

	stableRefs, err := oci.RefsForSpec(repoPrefix, diskSpec, "", image.ChannelStable)
	if err != nil {
		return "", "", err
	}
	unstableRefs, err := oci.RefsForSpec(repoPrefix, diskSpec, "", image.ChannelUnstable)
	if err != nil {
		return "", "", err
	}

	ok, err := existsFn(ctx, stableRefs.Arch.String())
	if err != nil {
		return "", "", fmt.Errorf("checking %s: %w", stableRefs.Arch.String(), err)
	}
	if ok {
		return stableRefs.Arch.String(), image.ChannelStable, nil
	}

	ok, err = existsFn(ctx, unstableRefs.Arch.String())
	if err != nil {
		return "", "", fmt.Errorf("checking %s: %w", unstableRefs.Arch.String(), err)
	}
	if ok {
		return unstableRefs.Arch.String(), image.ChannelUnstable, nil
	}
	return "", "", fmt.Errorf("no stable or unstable image published yet at %s (or %s); run 'ostopia gh build --new' to build missing images",
		stableRefs.Arch.String(), unstableRefs.Arch.String())
}

func (s *webServer) runVMLifecycle(vm *webVM, target vmboot.BootTarget, spec image.Spec, hasSpec bool) {
	defer close(vm.doneCh)

	if target.ImageDir == "" && target.OCIRef == "" && hasSpec {
		vm.mu.Lock()
		vm.phase = "checking ghcr.io..."
		vm.mu.Unlock()
		vm.broadcastState()

		refStr, ch, err := resolveWebOCIRef(vm.bootCtx, s.repoPrefix, spec, s.version, s.ociClient.Exists)
		if err != nil {
			vm.mu.Lock()
			if !vm.closed {
				vm.state = "error"
				vm.phase = "image unavailable"
				vm.errMsg = err.Error()
			}
			vm.mu.Unlock()
			vm.broadcastState()
			if vm.vncSockDir != "" {
				_ = os.RemoveAll(vm.vncSockDir)
			}
			return
		}
		target.OCIRef = refStr
		if ch == image.ChannelUnstable && s.version != image.VersionUnstable {
			vm.mu.Lock()
			vm.phase = "using unstable tag from ghcr.io..."
			vm.mu.Unlock()
			vm.broadcastState()
		}
	}

	stopTail := make(chan struct{})
	var tailOnce sync.Once
	startTail := func(serialPath string) {
		tailOnce.Do(func() {
			go vm.tailSerialFile(serialPath, stopTail)
		})
	}

	target.Hooks = &vmboot.BootHooks{
		OnSpec: func(spec image.Spec) {
			vm.mu.Lock()
			vm.imageID = spec.ID()
			vm.arch = spec.Arch
			vm.emulated = isArchEmulatedOnHost(spec.Arch)
			if prof, ok := vmboot.ProfileFor(spec); ok {
				if prof.VNCPassword != "" {
					vm.vncPass = prof.VNCPassword
				}
				vm.hasSerial = !prof.NoSerial
			}
			vm.mu.Unlock()
			vm.broadcastState()
		},
		OnPhase: func(status string) {
			vm.mu.Lock()
			vm.phase = status
			vm.mu.Unlock()
			vm.broadcastState()
		},
		OnProgress: func(pct int) {
			vm.mu.Lock()
			if pct > vm.bootPct {
				vm.bootPct = pct
			}
			vm.mu.Unlock()
			vm.broadcastState()
		},
		OnLazyDisk: func(d *oci.LazyDisk) {
			vm.mu.Lock()
			vm.lazy = d
			vm.mu.Unlock()
			go vm.pollOCIStats(d, stopTail)
		},
		OnSerialLog: func(path string) {
			startTail(path)
		},
		OnVNCReady: func(vncAddr string) {
			vm.mu.Lock()
			vm.vncReady = true
			vm.mu.Unlock()
			vm.broadcastState()
		},
	}

	var backends []vmboot.Backend
	switch {
	case spec.OS == "macos":
		backends = []vmboot.Backend{vmboot.BackendMantsana}
	case runtime.GOOS == "windows":
		backends = []vmboot.Backend{vmboot.BackendTHVKVM, vmboot.BackendQEMU}
	default:
		backends = []vmboot.Backend{vmboot.BackendQEMU, vmboot.BackendTHVKVM}
	}
	opts := vmboot.Options{
		Backends:    backends,
		Timeout:     s.timeout,
		QEMUBin:     s.qemuBin,
		THVBin:      s.thvBin,
		FirmwareDir: s.firmwareDir,
		OCICacheDir: s.ociCacheDir,
		OCIClient:   s.ociClient,
		GUI:         vm.gui,
		LogWriter:   io.Discard,
	}
	if vm.vncAddr != "" {
		if vm.vncNetwork == "unix" {
			opts.VNC = "unix:" + vm.vncAddr
		} else {
			opts.VNC = vm.vncAddr
		}
	}

	rvm, err := vmboot.Boot(vm.bootCtx, target, opts)
	if err != nil {
		close(stopTail)
		vm.mu.Lock()
		wasClosed := vm.closed
		if !wasClosed {
			vm.state = "error"
			vm.phase = "boot failed"
			vm.errMsg = err.Error()
		}
		vm.mu.Unlock()
		if !wasClosed {
			vm.broadcastState()
		}
		if vm.vncSockDir != "" {
			_ = os.RemoveAll(vm.vncSockDir)
		}
		return
	}

	vm.mu.Lock()
	if vm.closed {
		vm.mu.Unlock()
		close(stopTail)
		_ = rvm.Close()
		if vm.vncSockDir != "" {
			_ = os.RemoveAll(vm.vncSockDir)
		}
		return
	}
	vm.running = rvm
	vm.state = "ready"
	vm.phase = "ready"
	vm.bootPct = 100
	vm.sshPort = rvm.SSHPort
	vm.sshUser = rvm.Profile.SSHUser
	vm.sshPass = rvm.Profile.SSHPassword
	vm.vncPass = rvm.Profile.VNCPassword
	vm.bootMs = rvm.BootToSSH.Milliseconds()
	if vm.gui {
		vm.vncReady = true
	}
	if rvm.LazyDisk != nil {
		vm.ociStats = formatOCIStatsLine(rvm.LazyDisk.Stats())
	}
	vm.mu.Unlock()
	vm.broadcastState()

	// Keep serial tailing and OCI stats running until shutdown cancels bootCtx.
	<-vm.bootCtx.Done()
	close(stopTail)

	_ = rvm.Close()
	if vm.vncSockDir != "" {
		_ = os.RemoveAll(vm.vncSockDir)
	}
}

func (vm *webVM) shutdown() {
	vm.mu.Lock()
	if vm.closed {
		vm.mu.Unlock()
		<-vm.doneCh
		return
	}
	vm.closed = true
	vm.state = "stopping"
	vm.phase = "shutting down..."
	vm.mu.Unlock()

	vm.broadcastEvent("closed", map[string]string{"id": vm.id})
	vm.cancelBoot()
	<-vm.doneCh
}

func (vm *webVM) info() webVMInfo {
	vm.mu.Lock()
	defer vm.mu.Unlock()
	return vm.infoLocked()
}

func (vm *webVM) infoLocked() webVMInfo {
	return webVMInfo{
		ID:           vm.id,
		ImageID:      vm.imageID,
		Arch:         vm.arch,
		Emulated:     vm.emulated,
		GUI:          vm.gui,
		HasDisplay:   vm.hasDisplay,
		HasSerial:    vm.hasSerial,
		State:        vm.state,
		Phase:        vm.phase,
		BootProgress: vm.bootPct,
		Error:        vm.errMsg,
		OCIStats:     vm.ociStats,
		SSHPort:      vm.sshPort,
		SSHUser:      vm.sshUser,
		SSHPassword:  vm.sshPass,
		VNCPassword:  vm.vncPass,
		BootToSSHMs:  vm.bootMs,
		VNCReady:     vm.vncReady,
		CreatedAt:    vm.createdAt,
	}
}

func (vm *webVM) pollOCIStats(d *oci.LazyDisk, stop <-chan struct{}) {
	t := time.NewTicker(300 * time.Millisecond)
	defer t.Stop()
	var last string
	for {
		select {
		case <-stop:
			return
		case <-t.C:
			line := formatOCIStatsLine(d.Stats())
			if line == last {
				continue
			}
			last = line
			vm.mu.Lock()
			vm.ociStats = line
			vm.mu.Unlock()
			vm.broadcastState()
		}
	}
}

const maxWebSerialLines = 1500

func (vm *webVM) tailSerialFile(path string, stop <-chan struct{}) {
	var (
		offset  int64
		pending []byte
		buf     = make([]byte, 16<<10)
	)
	flush := func(lines []string) {
		if len(lines) == 0 {
			return
		}
		vm.mu.Lock()
		vm.serialLines = append(vm.serialLines, lines...)
		if len(vm.serialLines) > maxWebSerialLines {
			vm.serialLines = append([]string(nil), vm.serialLines[len(vm.serialLines)-maxWebSerialLines:]...)
		}
		vm.mu.Unlock()
		vm.broadcastEvent("serial", map[string]any{"lines": lines})
	}

	t := time.NewTicker(80 * time.Millisecond)
	defer t.Stop()
	var idleTicks int

	for {
		select {
		case <-stop:
			return
		case <-t.C:
			f, err := os.Open(path)
			if err != nil {
				continue
			}
			if _, err := f.Seek(offset, io.SeekStart); err != nil {
				_ = f.Close()
				continue
			}
			var gotBytes bool
			var out []string
			for {
				n, rerr := f.Read(buf)
				if n > 0 {
					gotBytes = true
					offset += int64(n)
					pending = append(pending, buf[:n]...)
					for {
						idx := bytes.IndexByte(pending, '\n')
						if idx < 0 {
							break
						}
						raw := pending[:idx]
						pending = pending[idx+1:]
						out = append(out, sanitizeConsoleLine(string(raw)))
					}
				}
				if rerr != nil {
					break
				}
			}
			_ = f.Close()

			if gotBytes {
				idleTicks = 0
			} else if len(pending) > 0 {
				idleTicks++
				// Flush prompts without a trailing newline after ~240ms of idle.
				if idleTicks >= 3 {
					if clean := sanitizeConsoleLine(string(pending)); clean != "" {
						out = append(out, clean)
					}
					pending = pending[:0]
					idleTicks = 0
				}
			}
			flush(out)
		}
	}
}

func (vm *webVM) subscribe() (chan webSSEEvent, webVMInfo, []string) {
	ch := make(chan webSSEEvent, 64)
	vm.mu.Lock()
	vm.subs[ch] = struct{}{}
	info := vm.infoLocked()
	lines := append([]string(nil), vm.serialLines...)
	vm.mu.Unlock()
	return ch, info, lines
}

func (vm *webVM) unsubscribe(ch chan webSSEEvent) {
	vm.mu.Lock()
	delete(vm.subs, ch)
	vm.mu.Unlock()
}

func (vm *webVM) broadcastState() {
	vm.broadcastEvent("state", vm.info())
}

func (vm *webVM) broadcastEvent(evType string, payload any) {
	b, err := json.Marshal(payload)
	if err != nil {
		return
	}
	ev := webSSEEvent{Type: evType, Data: b}
	vm.mu.Lock()
	for ch := range vm.subs {
		select {
		case ch <- ev:
		default:
			// Drop oldest queued event for slow consumers rather than blocking.
		}
	}
	vm.mu.Unlock()
}

func (s *webServer) serveVMEvents(w http.ResponseWriter, r *http.Request, vm *webVM) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")

	ch, info, lines := vm.subscribe()
	defer vm.unsubscribe(ch)

	snap, err := json.Marshal(map[string]any{
		"vm":    info,
		"lines": lines,
	})
	if err == nil {
		fmt.Fprintf(w, "event: snapshot\ndata: %s\n\n", snap)
		flusher.Flush()
	}

	keepalive := time.NewTicker(15 * time.Second)
	defer keepalive.Stop()

	for {
		select {
		case <-r.Context().Done():
			return
		case <-keepalive.C:
			fmt.Fprintf(w, ": ping\n\n")
			flusher.Flush()
		case ev := <-ch:
			fmt.Fprintf(w, "event: %s\ndata: %s\n\n", ev.Type, ev.Data)
			flusher.Flush()
			if ev.Type == "closed" {
				return
			}
		}
	}
}

func (s *webServer) serveVMVNC(w http.ResponseWriter, r *http.Request, vm *webVM) {
	if !vm.gui || vm.vncAddr == "" {
		http.Error(w, "VNC is not enabled for this VM", http.StatusBadRequest)
		return
	}

	wsSrv := websocket.Server{
		Handshake: func(cfg *websocket.Config, req *http.Request) error {
			// Accept noVNC's requested binary subprotocol if present.
			if len(cfg.Protocol) > 0 {
				cfg.Protocol = cfg.Protocol[:1]
			}
			return nil
		},
		Handler: func(ws *websocket.Conn) {
			defer ws.Close()
			ws.PayloadType = websocket.BinaryFrame

			// Wait briefly for the VMM to bind its VNC listener.
			var vncConn net.Conn
			deadline := time.Now().Add(20 * time.Second)
			for {
				c, err := net.DialTimeout(vm.vncNetwork, vm.vncAddr, time.Second)
				if err == nil {
					vncConn = c
					break
				}
				if time.Now().After(deadline) || vm.bootCtx.Err() != nil {
					log.Printf("web vnc %s: dial %s://%s failed: %v", vm.id, vm.vncNetwork, vm.vncAddr, err)
					return
				}
				select {
				case <-vm.bootCtx.Done():
					return
				case <-time.After(150 * time.Millisecond):
				}
			}
			defer vncConn.Close()

			done := make(chan struct{}, 2)
			go func() {
				_, _ = io.Copy(ws, vncConn)
				done <- struct{}{}
			}()
			go func() {
				_, _ = io.Copy(vncConn, ws)
				done <- struct{}{}
			}()
			select {
			case <-done:
			case <-vm.bootCtx.Done():
			}
		},
	}
	wsSrv.ServeHTTP(w, r)
}

const (
	sshFrameStdin  byte = 0x00
	sshFrameResize byte = 0x01
)

func (s *webServer) serveVMSSH(w http.ResponseWriter, r *http.Request, vm *webVM) {
	vm.mu.Lock()
	rvm := vm.running
	vm.mu.Unlock()
	if rvm == nil || rvm.SSHClient == nil {
		http.Error(w, "SSH is not ready yet for this VM", http.StatusServiceUnavailable)
		return
	}

	cols := parseTermDim(r.URL.Query().Get("cols"), 100, 20, 400)
	rows := parseTermDim(r.URL.Query().Get("rows"), 30, 5, 200)

	wsSrv := websocket.Server{
		Handler: func(ws *websocket.Conn) {
			defer ws.Close()
			ws.PayloadType = websocket.BinaryFrame

			// Open a multiplexed SSH session on the already-authenticated client
			// (auto-authenticated with the VM profile's username and password).
			sess, err := rvm.SSHClient.NewSession()
			if err != nil {
				_, _ = ws.Write([]byte(fmt.Sprintf("\r\n[ostopia ssh error: %v]\r\n", err)))
				return
			}
			defer sess.Close()

			modes := ssh.TerminalModes{
				ssh.ECHO:          1,
				ssh.TTY_OP_ISPEED: 14400,
				ssh.TTY_OP_OSPEED: 14400,
			}
			hasPTY := true
			if err := sess.RequestPty("xterm-256color", rows, cols, modes); err != nil {
				// Some minimal SSH daemons (e.g. Plan 9 cisshd) run without PTY.
				hasPTY = false
			}

			stdinPipe, err := sess.StdinPipe()
			if err != nil {
				_, _ = ws.Write([]byte(fmt.Sprintf("\r\n[ostopia ssh stdin error: %v]\r\n", err)))
				return
			}
			stdoutPipe, err := sess.StdoutPipe()
			if err != nil {
				_, _ = ws.Write([]byte(fmt.Sprintf("\r\n[ostopia ssh stdout error: %v]\r\n", err)))
				return
			}
			stderrPipe, err := sess.StderrPipe()
			if err != nil {
				_, _ = ws.Write([]byte(fmt.Sprintf("\r\n[ostopia ssh stderr error: %v]\r\n", err)))
				return
			}

			if err := sess.Shell(); err != nil {
				_, _ = ws.Write([]byte(fmt.Sprintf("\r\n[ostopia ssh shell error: %v]\r\n", err)))
				return
			}

			var wsMu sync.Mutex
			writeWS := func(p []byte) error {
				wsMu.Lock()
				defer wsMu.Unlock()
				return websocket.Message.Send(ws, p)
			}

			var wg sync.WaitGroup
			pump := func(src io.Reader) {
				defer wg.Done()
				buf := make([]byte, 16<<10)
				for {
					n, rerr := src.Read(buf)
					if n > 0 {
						chunk := make([]byte, n)
						copy(chunk, buf[:n])
						if werr := writeWS(chunk); werr != nil {
							return
						}
					}
					if rerr != nil {
						return
					}
				}
			}
			wg.Add(2)
			go pump(stdoutPipe)
			go pump(stderrPipe)

			// Close the session when the VM shuts down or browser disconnects.
			stopRead := make(chan struct{})
			go func() {
				select {
				case <-vm.bootCtx.Done():
					_ = stdinPipe.Close()
					_ = sess.Close()
					_ = ws.Close()
				case <-stopRead:
				}
			}()

			// Read client frames: 0x00 = raw stdin bytes, 0x01 = JSON resize.
			go func() {
				defer stdinPipe.Close()
				for {
					var frame []byte
					if err := websocket.Message.Receive(ws, &frame); err != nil {
						_ = sess.Close()
						return
					}
					if len(frame) == 0 {
						continue
					}
					switch frame[0] {
					case sshFrameStdin:
						if len(frame) > 1 {
							if _, err := stdinPipe.Write(frame[1:]); err != nil {
								return
							}
						}
					case sshFrameResize:
						if !hasPTY {
							continue
						}
						var sz struct {
							Cols int `json:"cols"`
							Rows int `json:"rows"`
						}
						if json.Unmarshal(frame[1:], &sz) == nil && sz.Cols > 0 && sz.Rows > 0 {
							_ = sess.WindowChange(sz.Rows, sz.Cols)
						}
					}
				}
			}()

			_ = sess.Wait()
			wg.Wait()
			close(stopRead)
		},
	}
	wsSrv.ServeHTTP(w, r)
}

func parseTermDim(s string, def, minVal, maxVal int) int {
	n, err := strconv.Atoi(s)
	if err != nil || n < minVal || n > maxVal {
		return def
	}
	return n
}

func shortWebTempDir(prefix string) (string, error) {
	if len(os.TempDir()) > 40 {
		if st, err := os.Stat("/tmp"); err == nil && st.IsDir() {
			return os.MkdirTemp("/tmp", prefix+"*")
		}
	}
	return os.MkdirTemp("", prefix+"*")
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}
