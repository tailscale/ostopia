// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/tailscale/ostopia"
	"github.com/tailscale/ostopia/bootcheck"
	"github.com/tailscale/ostopia/image"
	"github.com/tailscale/ostopia/imgtest"
	"github.com/tailscale/ostopia/oci"
	"github.com/tailscale/ostopia/vmboot"
)

func runBootcheck(reg *ostopia.Registry, args []string) error {
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" || args[0] == "help" {
		printBootcheckUsage()
		return nil
	}
	sub := args[0]
	if strings.HasPrefix(sub, "-") {
		return runBootcheckStatus(reg, args)
	}
	switch sub {
	case "status":
		return runBootcheckStatus(reg, args[1:])
	case "import":
		return runBootcheckImport(args[1:])
	case "run":
		return runBootcheckRun(reg, args[1:])
	case "serve":
		return runBootcheckServe(reg, args[1:])
	default:
		return fmt.Errorf("unknown bootcheck subcommand %q (want status, import, run, or serve)", sub)
	}
}

func printBootcheckUsage() {
	fmt.Fprintln(os.Stderr, `Usage:
  ostopia bootcheck status [flags]    query validation status and stale/missing/failing cells
  ostopia bootcheck import [file|-]   import 'ostopia test --json' results into bootcheck/
  ostopia bootcheck run [flags]       re-validate stale/missing/failing images and record results
  ostopia bootcheck serve [flags]     serve the live HTML status dashboard (e.g. --listen=:9259)

Examples:
  ostopia bootcheck status --vmm=thv --since-thv=35b3b5594 --thv-repo=../thv --only=stale,missing,fail
  ostopia bootcheck status --mode=thv-nitro --since=7d --format=oci
  ostopia bootcheck status --vmm=qemu --since-qemu=10.2.0 --format=matrix
  ostopia test --json --backends=thv-nitro ... | ostopia bootcheck import -
  ostopia bootcheck run --mode=thv-kvm --since-thv=HEAD --thv-repo=../thv --from-ghcr
  ostopia bootcheck serve --listen=:9259`)
}

type bootcheckQueryFlags struct {
	dir          string
	since        string
	sinceTHV     string
	sinceQEMU    string
	sinceOStopia string
	thvRepo      string
	ostopiaRepo  string
	vmm          string
	accel        string
	mode         string
	hostOS       string
	hostArch     string
	gui          string
	osFilter     string
	distro       string
	version      string
	arch         string
	publicOnly   bool
	only         string
}

func registerBootcheckQueryFlags(fs *flag.FlagSet, f *bootcheckQueryFlags) {
	fs.StringVar(&f.dir, "dir", bootcheck.DefaultDir, "bootcheck forest directory")
	fs.StringVar(&f.since, "since", "", "flag validations older than this cutoff as STALE (RFC3339, YYYY-MM-DD, or duration like 7d/24h)")
	fs.StringVar(&f.sinceTHV, "since-thv", "", "flag thv validations predating this commit or version as STALE")
	fs.StringVar(&f.sinceQEMU, "since-qemu", "", "flag qemu validations with version < this value as STALE (e.g. 10.2.0)")
	fs.StringVar(&f.sinceOStopia, "since-ostopia", "", "flag validations predating this ostopia commit as STALE")
	fs.StringVar(&f.thvRepo, "thv-repo", "", "path to local thv git repo for --since-thv git ancestry checks")
	fs.StringVar(&f.ostopiaRepo, "ostopia-repo", ".", "path to local ostopia git repo for --since-ostopia git ancestry checks")
	fs.StringVar(&f.vmm, "vmm", "", "comma-separated VMMs to include (qemu,thv,firecracker,mantsana)")
	fs.StringVar(&f.accel, "accel", "", "comma-separated accelerators to include (kvm,nitro,whpx,hvf,tcg,vz)")
	fs.StringVar(&f.mode, "mode", "", "comma-separated shorthand modes (e.g. thv-kvm,thv-nitro,thv-whpx,thv-hvf,qemu-kvm,qemu-tcg)")
	fs.StringVar(&f.hostOS, "host-os", "", "comma-separated host OSes (linux,windows,darwin)")
	fs.StringVar(&f.hostArch, "host-arch", "", "comma-separated host arches (amd64,arm64)")
	fs.StringVar(&f.gui, "gui", "", "filter by GUI mode: true, false, or empty for both")
	fs.StringVar(&f.osFilter, "os", "", "filter guest OS (e.g. linux, android, freebsd)")
	fs.StringVar(&f.distro, "distro", "", "filter guest distro (e.g. ubuntu, aosp)")
	fs.StringVar(&f.version, "version", "", "filter guest OS version")
	fs.StringVar(&f.arch, "arch", "", "filter guest arch (amd64, arm64, 386, ...)")
	fs.BoolVar(&f.publicOnly, "public-only", false, "only include public GHCR images (skip BYO Windows, macOS, AIX)")
	fs.StringVar(&f.only, "only", "", "comma-separated cell states to include (pass,stale,missing,fail)")
}

func (f *bootcheckQueryFlags) toQuery() (bootcheck.Query, error) {
	q := bootcheck.Query{
		Filter: image.Filter{
			OS:      f.osFilter,
			Distro:  f.distro,
			Version: f.version,
			Arch:    f.arch,
		},
		PublicOnly:   f.publicOnly,
		SinceTHV:     strings.TrimSpace(f.sinceTHV),
		THVRepo:      strings.TrimSpace(f.thvRepo),
		SinceQEMU:    strings.TrimSpace(f.sinceQEMU),
		SinceOStopia: strings.TrimSpace(f.sinceOStopia),
		OStopiaRepo:  strings.TrimSpace(f.ostopiaRepo),
	}
	if f.since != "" {
		t, err := bootcheck.ParseSince(f.since, time.Now().UTC())
		if err != nil {
			return q, err
		}
		q.Since = t
	}
	q.VMMs = splitCSV(f.vmm)
	q.Accels = splitCSV(f.accel)
	for _, m := range splitCSV(f.mode) {
		v, a, err := bootcheck.ParseModeShorthand(m)
		if err != nil {
			return q, err
		}
		if v != "" && !slices.Contains(q.VMMs, v) {
			q.VMMs = append(q.VMMs, v)
		}
		if a != "" && !slices.Contains(q.Accels, a) {
			q.Accels = append(q.Accels, a)
		}
	}
	q.HostOSes = splitCSV(f.hostOS)
	q.HostArches = splitCSV(f.hostArch)
	switch strings.ToLower(strings.TrimSpace(f.gui)) {
	case "":
	case "true", "1", "yes":
		b := true
		q.GUI = &b
	case "false", "0", "no":
		b := false
		q.GUI = &b
	default:
		return q, fmt.Errorf("invalid --gui %q (want true or false)", f.gui)
	}
	for _, st := range splitCSV(f.only) {
		switch strings.ToUpper(st) {
		case string(bootcheck.StatePass):
			q.Only = append(q.Only, bootcheck.StatePass)
		case string(bootcheck.StateStale):
			q.Only = append(q.Only, bootcheck.StateStale)
		case string(bootcheck.StateMissing):
			q.Only = append(q.Only, bootcheck.StateMissing)
		case string(bootcheck.StateFail):
			q.Only = append(q.Only, bootcheck.StateFail)
		default:
			return q, fmt.Errorf("unknown --only state %q (want pass, stale, missing, or fail)", st)
		}
	}
	return q, nil
}

func splitCSV(s string) []string {
	var out []string
	for part := range strings.SplitSeq(s, ",") {
		part = strings.TrimSpace(part)
		if part != "" {
			out = append(out, part)
		}
	}
	return out
}

func runBootcheckStatus(reg *ostopia.Registry, args []string) error {
	fs := flag.NewFlagSet("ostopia bootcheck status", flag.ContinueOnError)
	var qf bootcheckQueryFlags
	registerBootcheckQueryFlags(fs, &qf)
	format := fs.String("format", "table", "output format: table, ids, oci, json, or matrix")
	channel := fs.String("channel", string(image.ChannelStable), "OCI tag channel for --format=oci (stable or unstable)")
	repoPrefix := fs.String("repo-prefix", oci.DefaultRepoPrefix, "OCI repository prefix for --format=oci")
	if err := fs.Parse(args); err != nil {
		return err
	}
	q, err := qf.toQuery()
	if err != nil {
		return err
	}
	store, err := bootcheck.LoadAll(qf.dir)
	if err != nil {
		return err
	}
	evals := bootcheck.Evaluate(reg, store, q)

	switch *format {
	case "json":
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(evals)
	case "ids":
		seen := map[string]bool{}
		for _, e := range evals {
			if seen[e.ImageID] {
				continue
			}
			seen[e.ImageID] = true
			fmt.Println(e.ImageID)
		}
		return nil
	case "oci":
		seen := map[string]bool{}
		for _, e := range evals {
			if seen[e.ImageID] || !bootcheck.IsPublicGHCR(vmboot.DiskImageSpec(e.Spec)) {
				continue
			}
			seen[e.ImageID] = true
			refs, err := oci.RefsForSpec(*repoPrefix, vmboot.DiskImageSpec(e.Spec), "", image.Channel(*channel))
			if err != nil {
				return err
			}
			fmt.Println(refs.Arch.String())
		}
		return nil
	case "matrix":
		return printBootcheckMatrix(os.Stdout, evals)
	case "table":
		return printBootcheckTable(os.Stdout, evals)
	default:
		return fmt.Errorf("unknown --format %q (want table, ids, oci, json, or matrix)", *format)
	}
}

func printBootcheckTable(w io.Writer, evals []bootcheck.CellEval) error {
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "IMAGE\tMODE\tHOST\tSTATE\tSSH\tEXTENTS\tVMM VERSION\tTESTED\tNOTES")
	var nPass, nStale, nMissing, nFail int
	for _, e := range evals {
		switch e.State {
		case bootcheck.StatePass:
			nPass++
		case bootcheck.StateStale:
			nStale++
		case bootcheck.StateMissing:
			nMissing++
		case bootcheck.StateFail:
			nFail++
		}
		mode := e.Key.Mode()
		if e.Key.GUI {
			mode += "+gui"
		}
		host := e.Key.HostOS + "/" + e.Key.HostArch
		sshStr, extStr, vmmVer, tested, notes := "-", "-", "-", "-", e.Reason
		if e.Record != nil {
			if e.Record.BootToSSHSec > 0 {
				sshStr = fmt.Sprintf("%.2fs", e.Record.BootToSSHSec)
			}
			extStr = formatExtentsSummary(e.Record)
			if e.Record.VMMVersion != "" {
				vmmVer = e.Record.VMMVersion
			}
			if !e.Record.TestedAt.IsZero() {
				tested = e.Record.TestedAt.UTC().Format("2006-01-02 15:04Z")
			}
			if e.Record.Host != "" && notes == "" {
				notes = e.Record.Host
			}
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n",
			e.ImageID, mode, host, e.State, sshStr, extStr, vmmVer, tested, notes)
	}
	if err := tw.Flush(); err != nil {
		return err
	}
	fmt.Fprintf(w, "\nsummary: %d cells (%d PASS, %d STALE, %d MISSING, %d FAIL)\n",
		len(evals), nPass, nStale, nMissing, nFail)
	return nil
}

func printBootcheckMatrix(w io.Writer, evals []bootcheck.CellEval) error {
	type col struct {
		mode string
		gui  bool
	}
	var cols []col
	colIdx := map[col]int{}
	var imgOrder []string
	grid := map[string]map[col]bootcheck.CellEval{}
	for _, e := range evals {
		c := col{mode: e.Key.Mode(), gui: e.Key.GUI}
		if _, ok := colIdx[c]; !ok {
			colIdx[c] = len(cols)
			cols = append(cols, c)
		}
		if _, ok := grid[e.ImageID]; !ok {
			imgOrder = append(imgOrder, e.ImageID)
			grid[e.ImageID] = map[col]bootcheck.CellEval{}
		}
		grid[e.ImageID][c] = e
	}
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprint(tw, "IMAGE")
	for _, c := range cols {
		lbl := c.mode
		if c.gui {
			lbl += "+gui"
		}
		fmt.Fprintf(tw, "\t%s", lbl)
	}
	fmt.Fprintln(tw)
	for _, id := range imgOrder {
		fmt.Fprint(tw, id)
		for _, c := range cols {
			e, ok := grid[id][c]
			if !ok {
				fmt.Fprint(tw, "\t-")
				continue
			}
			cell := string(e.State)
			if e.Record != nil && e.Record.BootToSSHSec > 0 && (e.State == bootcheck.StatePass || e.State == bootcheck.StateStale) {
				if e.State == bootcheck.StatePass {
					cell = fmt.Sprintf("%.1fs", e.Record.BootToSSHSec)
				} else {
					cell = fmt.Sprintf("%.1fs*", e.Record.BootToSSHSec)
				}
			}
			fmt.Fprintf(tw, "\t%s", cell)
		}
		fmt.Fprintln(tw)
	}
	return tw.Flush()
}

func formatExtentsSummary(r *bootcheck.Record) string {
	if r == nil {
		return "-"
	}
	switch {
	case r.BootExtentsBytes > 0 && r.BootExtentsArchiveBytes > 0:
		return fmt.Sprintf("%s (%s zst)", bootcheck.FormatBytes(r.BootExtentsBytes), bootcheck.FormatBytes(r.BootExtentsArchiveBytes))
	case r.BootExtentsBytes > 0:
		return bootcheck.FormatBytes(r.BootExtentsBytes)
	case r.BootExtentsArchiveBytes > 0:
		return bootcheck.FormatBytes(r.BootExtentsArchiveBytes) + " zst"
	default:
		return "-"
	}
}

func runBootcheckImport(args []string) error {
	fs := flag.NewFlagSet("ostopia bootcheck import", flag.ContinueOnError)
	dir := fs.String("dir", bootcheck.DefaultDir, "bootcheck forest directory")
	thvRepo := fs.String("thv-repo", "", "optional path to local thv git repo to resolve vmm_commit_time")
	if err := fs.Parse(args); err != nil {
		return err
	}
	inputs := fs.Args()
	if len(inputs) == 0 {
		inputs = []string{"-"}
	}

	var total, written, skipped int
	for _, in := range inputs {
		var data []byte
		var err error
		if in == "-" {
			data, err = io.ReadAll(os.Stdin)
		} else {
			data, err = os.ReadFile(in)
		}
		if err != nil {
			return err
		}
		results, err := parseTestResultsJSON(data)
		if err != nil {
			return fmt.Errorf("parsing %s: %w", in, err)
		}
		for _, res := range results {
			total++
			if res.VMMCommit != "" && res.VMMCommitTime.IsZero() && *thvRepo != "" {
				if out, err := exec.Command("git", "-C", *thvRepo, "show", "-s", "--format=%cI", res.VMMCommit).Output(); err == nil {
					if t, err := time.Parse(time.RFC3339, strings.TrimSpace(string(out))); err == nil {
						res.VMMCommitTime = t.UTC()
					}
				}
			}
			if res.Status == imgtest.StatusSkip {
				skipped++
				continue
			}
			if err := bootcheck.UpsertResult(*dir, res); err != nil {
				return err
			}
			written++
		}
	}
	fmt.Fprintf(os.Stderr, "bootcheck import: %d results read, %d recorded, %d skipped\n", total, written, skipped)
	return nil
}

// parseTestResultsJSON accepts either a JSON array ([]imgtest.Result), a single
// JSON object (imgtest.Result), or newline-delimited JSON objects.
func parseTestResultsJSON(data []byte) ([]imgtest.Result, error) {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 {
		return nil, nil
	}
	if trimmed[0] == '[' {
		var out []imgtest.Result
		if err := json.Unmarshal(trimmed, &out); err != nil {
			return nil, err
		}
		return out, nil
	}
	var out []imgtest.Result
	sc := bufio.NewScanner(bytes.NewReader(trimmed))
	sc.Buffer(make([]byte, 0, 64<<10), 4<<20)
	for sc.Scan() {
		line := bytes.TrimSpace(sc.Bytes())
		if len(line) == 0 {
			continue
		}
		if line[0] == '[' {
			var batch []imgtest.Result
			if err := json.Unmarshal(line, &batch); err != nil {
				return nil, err
			}
			out = append(out, batch...)
			continue
		}
		var one imgtest.Result
		if err := json.Unmarshal(line, &one); err != nil {
			return nil, err
		}
		out = append(out, one)
	}
	return out, sc.Err()
}

func runBootcheckRun(reg *ostopia.Registry, args []string) error {
	fs := flag.NewFlagSet("ostopia bootcheck run", flag.ContinueOnError)
	var qf bootcheckQueryFlags
	registerBootcheckQueryFlags(fs, &qf)
	var (
		fromGHCR       = fs.Bool("from-ghcr", true, "boot public images directly from ghcr.io OCI refs")
		channel        = fs.String("channel", "auto", "image channel: auto (try stable then unstable), stable, or unstable")
		repoPrefix     = fs.String("repo-prefix", oci.DefaultRepoPrefix, "OCI repository prefix for --from-ghcr")
		outputRoot     = fs.String("output-root", "", "local built images directory (used when --from-ghcr=false)")
		timeout        = fs.Duration("timeout", 3*time.Minute, "per-backend boot and smoke test timeout")
		qemuBin        = fs.String("qemu-bin", "", "override qemu-system-* binary path")
		firecrackerBin = fs.String("firecracker-bin", "", "override firecracker binary path")
		thvBin         = fs.String("thv-bin", "", "override thv binary path")
		firmwareDir    = fs.String("firmware-dir", "", "directory containing VMM firmware blobs")
		ociCacheDir    = fs.String("oci-cache", "", "local cache directory for lazy OCI disk blocks")
		dryRun         = fs.Bool("dry-run", false, "print planned validations without running VMs")
		verbose        = fs.Bool("verbose", false, "stream detailed VMM and SSH output")
	)
	if err := fs.Parse(args); err != nil {
		return err
	}
	if qf.only == "" {
		qf.only = "stale,missing,fail"
	}
	if qf.hostOS == "" {
		qf.hostOS = runtime.GOOS
	}
	if qf.hostArch == "" {
		qf.hostArch = runtime.GOARCH
	}
	q, err := qf.toQuery()
	if err != nil {
		return err
	}
	store, err := bootcheck.LoadAll(qf.dir)
	if err != nil {
		return err
	}
	evals := bootcheck.Evaluate(reg, store, q)
	if len(evals) == 0 {
		fmt.Fprintln(os.Stderr, "bootcheck run: nothing to validate (all matching cells are fresh PASS)")
		return nil
	}

	if *dryRun {
		return printBootcheckTable(os.Stdout, evals)
	}

	outRoot := *outputRoot
	if outRoot == "" {
		wd, err := os.Getwd()
		if err != nil {
			return err
		}
		outRoot = filepath.Join(wd, "output")
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	var allResults []imgtest.Result
	for _, e := range evals {
		be, ok := backendForKey(e.Key)
		if !ok {
			fmt.Fprintf(os.Stderr, "skip %s %s: no vmboot backend mapping\n", e.ImageID, e.Key.Label())
			continue
		}
		opts := imgtest.Options{
			Options: vmboot.Options{
				Backends:       []vmboot.Backend{be},
				Timeout:        *timeout,
				QEMUBin:        *qemuBin,
				FirecrackerBin: *firecrackerBin,
				THVBin:         *thvBin,
				FirmwareDir:    *firmwareDir,
				OCICacheDir:    *ociCacheDir,
				OCIArch:        e.Spec.Arch,
				GUI:            e.Key.GUI,
				Verbose:        *verbose,
				LogWriter:      os.Stderr,
			},
			THVRepo: qf.thvRepo,
			OnResult: func(res imgtest.Result) {
				if err := bootcheck.UpsertResult(qf.dir, res); err != nil {
					fmt.Fprintf(os.Stderr, "warning: recording bootcheck for %s: %v\n", res.ImageID, err)
				}
			},
		}

		var (
			res []imgtest.Result
			err error
		)
		opts.Spec = e.Spec
		diskSpec := vmboot.DiskImageSpec(e.Spec)
		if *fromGHCR && bootcheck.IsPublicGHCR(diskSpec) {
			chans := []image.Channel{image.Channel(*channel)}
			if *channel == "auto" {
				chans = []image.Channel{image.ChannelStable, image.ChannelUnstable}
			}
			for i, ch := range chans {
				refs, rerr := oci.RefsForSpec(*repoPrefix, diskSpec, "", ch)
				if rerr != nil {
					err = rerr
					break
				}
				res, err = imgtest.RunOCI(ctx, refs.Arch.String(), opts)
				if err == nil || i == len(chans)-1 || !strings.Contains(err.Error(), "not found") {
					break
				}
			}
		} else {
			ver := image.Version(*channel)
			if *channel == "auto" {
				ver = image.VersionStable
			}
			img, rerr := image.ResolveVersion(outRoot, diskSpec, ver)
			if rerr != nil {
				fmt.Fprintf(os.Stderr, "skip %s: %v\n", e.ImageID, rerr)
				continue
			}
			res, err = imgtest.RunImage(ctx, filepath.Dir(img.Disk), opts)
		}
		if err != nil {
			fmt.Fprintf(os.Stderr, "error testing %s (%s): %v\n", e.ImageID, e.Key.Label(), err)
			continue
		}
		allResults = append(allResults, res...)
		if ctx.Err() != nil {
			break
		}
	}

	fmt.Fprintln(os.Stdout)
	imgtest.FormatTable(os.Stdout, allResults)
	if imgtest.HasFailure(allResults) {
		return errors.New("one or more bootcheck validations failed")
	}
	return nil
}

func backendForKey(k bootcheck.Key) (vmboot.Backend, bool) {
	switch k.VMM {
	case "qemu":
		return vmboot.BackendQEMU, true
	case "thv":
		if k.Accel == "nitro" {
			return vmboot.BackendTHVNitro, true
		}
		return vmboot.BackendTHVKVM, true
	case "firecracker":
		return vmboot.BackendFirecracker, true
	case "mantsana":
		return vmboot.BackendMantsana, true
	default:
		return "", false
	}
}
