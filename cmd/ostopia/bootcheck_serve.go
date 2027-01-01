// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"html/template"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/tailscale/ostopia"
	"github.com/tailscale/ostopia/bootcheck"
	"github.com/tailscale/ostopia/image"
	"github.com/tailscale/ostopia/vmboot"
)

type serveCell struct {
	State  string // "pass", "stale", "fail", "missing", "na"
	Label  string
	Detail string
}

type serveRow struct {
	ID             string
	Arch           string
	OS             string
	Desc           string
	Public         bool
	DiskSize       string
	BootExtents    string
	BootExtentsSub string
	QEMU           serveCell
	QEMUGUI        serveCell
	QEMUDarwin     serveCell // macOS HVF (native arm64)
	QEMUTCG        serveCell // software emulation (Linux or macOS TCG)
	THVKVM         serveCell
	THVKVMGUI      serveCell
	THVWin         serveCell // Windows WHPX
	THVMac         serveCell // macOS HVF
	THVNitro       serveCell
	Other          serveCell // firecracker / mantsana if supported or recorded
	LatestVMM      string
	LatestHost     string
	LatestTested   string
	RowClass       string
}

type servePageData struct {
	Now          string
	Dir          string
	Since        string
	SinceTHV     string
	SinceQEMU    string
	OSFilter     string
	ArchFilter   string
	OnlyNeedsVal bool
	ShowTHVWin   bool
	ShowTHVMac   bool
	ShowDarwinQ  bool
	ShowQEMUTCG  bool

	TotalImages  int
	CellsPass    int
	CellsStale   int
	CellsFail    int
	CellsMissing int
	QEMUPass     int
	THVKVMPass   int
	THVNitroPass int

	Rows []serveRow
}

func runBootcheckServe(reg *ostopia.Registry, args []string) error {
	fs := flag.NewFlagSet("ostopia bootcheck serve", flag.ContinueOnError)
	var (
		listen      = fs.String("listen", ":9259", "HTTP listen address for the bootcheck dashboard")
		dir         = fs.String("dir", bootcheck.DefaultDir, "bootcheck forest directory")
		thvRepo     = fs.String("thv-repo", "", "optional local thv git repo for ?since_thv= ancestry checks")
		ostopiaRepo = fs.String("ostopia-repo", ".", "optional local ostopia git repo for ?since_ostopia= ancestry checks")
	)
	if err := fs.Parse(args); err != nil {
		return err
	}

	buildQuery := func(r *http.Request) (bootcheck.Query, error) {
		qp := r.URL.Query()
		q := bootcheck.Query{
			Filter: image.Filter{
				OS:      strings.TrimSpace(qp.Get("os")),
				Distro:  strings.TrimSpace(qp.Get("distro")),
				Version: strings.TrimSpace(qp.Get("version")),
				Arch:    strings.TrimSpace(qp.Get("arch")),
			},
			PublicOnly:   qp.Get("public") == "1",
			SinceTHV:     strings.TrimSpace(qp.Get("since_thv")),
			THVRepo:      *thvRepo,
			SinceQEMU:    strings.TrimSpace(qp.Get("since_qemu")),
			SinceOStopia: strings.TrimSpace(qp.Get("since_ostopia")),
			OStopiaRepo:  *ostopiaRepo,
		}
		if s := strings.TrimSpace(qp.Get("since")); s != "" {
			t, err := bootcheck.ParseSince(s, time.Now().UTC())
			if err != nil {
				return q, err
			}
			q.Since = t
		}
		return q, nil
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/api/status.json", func(w http.ResponseWriter, r *http.Request) {
		q, err := buildQuery(r)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		store, err := bootcheck.LoadAll(*dir)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		evals := bootcheck.Evaluate(reg, store, q)
		w.Header().Set("Content-Type", "application/json")
		enc := json.NewEncoder(w)
		enc.SetIndent("", "  ")
		_ = enc.Encode(evals)
	})

	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		q, err := buildQuery(r)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		store, err := bootcheck.LoadAll(*dir)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		data := buildServePageData(reg, store, q, *dir, r.URL.Query().Get("since"), r.URL.Query().Get("needs") == "1")
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		if err := bootcheckPageTmpl.Execute(w, data); err != nil {
			fmt.Fprintf(os.Stderr, "bootcheck serve template error: %v\n", err)
		}
	})

	fmt.Fprintf(os.Stderr, "ostopia bootcheck dashboard listening on http://%s (dir=%s)\n", *listen, *dir)
	return http.ListenAndServe(*listen, mux)
}

func buildServePageData(
	reg *ostopia.Registry,
	store map[string][]bootcheck.Record,
	q bootcheck.Query,
	dir, sinceRaw string,
	onlyNeedsVal bool,
) servePageData {
	evals := bootcheck.Evaluate(reg, store, q)
	byImage := map[string][]bootcheck.CellEval{}
	for _, e := range evals {
		byImage[e.ImageID] = append(byImage[e.ImageID], e)
	}

	pd := servePageData{
		Now:          time.Now().UTC().Format("2006-01-02 15:04:05 UTC"),
		Dir:          dir,
		Since:        sinceRaw,
		SinceTHV:     q.SinceTHV,
		SinceQEMU:    q.SinceQEMU,
		OSFilter:     q.Filter.OS,
		ArchFilter:   q.Filter.Arch,
		OnlyNeedsVal: onlyNeedsVal,
	}

	for _, b := range reg.Matching(q.Filter) {
		spec := b.Spec()
		if q.PublicOnly && !bootcheck.IsPublicGHCR(spec) {
			continue
		}
		prof, ok := vmboot.ProfileFor(spec)
		if !ok {
			continue
		}
		id := spec.ID()
		cells := byImage[id]

		na := serveCell{State: "na", Label: "n/a", Detail: "Not applicable for this image"}
		row := serveRow{
			ID:         id,
			Arch:       spec.Arch,
			OS:         spec.OS,
			Desc:       b.Desc(),
			Public:     bootcheck.IsPublicGHCR(spec),
			DiskSize:   "-",
			QEMU:       na,
			QEMUGUI:    na,
			QEMUDarwin: na,
			QEMUTCG:    na,
			THVKVM:     na,
			THVKVMGUI:  na,
			THVWin:     na,
			THVMac:     na,
			THVNitro:   na,
			Other:      na,
		}

		var diskBytes, extBytes, extArchBytes int64
		var latestRec *bootcheck.Record
		needsVal := false

		for _, e := range cells {
			switch e.State {
			case bootcheck.StatePass:
				pd.CellsPass++
			case bootcheck.StateStale:
				pd.CellsStale++
				needsVal = true
			case bootcheck.StateFail:
				pd.CellsFail++
				needsVal = true
			case bootcheck.StateMissing:
				pd.CellsMissing++
				needsVal = true
			}
			sc := toServeCell(e)
			if e.Record != nil {
				if e.Record.DiskSizeBytes > 0 {
					diskBytes = e.Record.DiskSizeBytes
				}
				if e.Record.BootExtentsBytes > 0 {
					extBytes = e.Record.BootExtentsBytes
				}
				if e.Record.BootExtentsArchiveBytes > 0 {
					extArchBytes = e.Record.BootExtentsArchiveBytes
				}
				if latestRec == nil || e.Record.TestedAt.After(latestRec.TestedAt) {
					r := *e.Record
					latestRec = &r
				}
			}

			switch {
			case e.Key.VMM == "qemu" && e.Key.Accel == "kvm" && !e.Key.GUI && e.Key.HostOS == "linux":
				row.QEMU = mergeServeCell(row.QEMU, sc)
				if e.State == bootcheck.StatePass {
					pd.QEMUPass++
				}
			case e.Key.VMM == "qemu" && e.Key.Accel == "kvm" && e.Key.GUI && e.Key.HostOS == "linux":
				row.QEMUGUI = mergeServeCell(row.QEMUGUI, sc)
			case e.Key.VMM == "qemu" && e.Key.Accel == "hvf" && !e.Key.GUI && e.Key.HostOS == "darwin":
				pd.ShowDarwinQ = true
				row.QEMUDarwin = mergeServeCell(row.QEMUDarwin, sc)
			case e.Key.VMM == "qemu" && e.Key.Accel == "tcg" && !e.Key.GUI:
				pd.ShowQEMUTCG = true
				row.QEMUTCG = mergeServeCell(row.QEMUTCG, sc)
			case e.Key.VMM == "thv" && e.Key.Accel == "kvm" && !e.Key.GUI:
				row.THVKVM = mergeServeCell(row.THVKVM, sc)
				if e.State == bootcheck.StatePass {
					pd.THVKVMPass++
				}
			case e.Key.VMM == "thv" && e.Key.Accel == "kvm" && e.Key.GUI:
				row.THVKVMGUI = mergeServeCell(row.THVKVMGUI, sc)
			case e.Key.VMM == "thv" && e.Key.Accel == "nitro":
				row.THVNitro = mergeServeCell(row.THVNitro, sc)
				if e.State == bootcheck.StatePass {
					pd.THVNitroPass++
				}
			case e.Key.VMM == "thv" && e.Key.Accel == "whpx":
				pd.ShowTHVWin = true
				row.THVWin = mergeServeCell(row.THVWin, sc)
			case e.Key.VMM == "thv" && (e.Key.Accel == "hvf" || e.Key.Accel == "vz"):
				pd.ShowTHVMac = true
				row.THVMac = mergeServeCell(row.THVMac, sc)
			case e.Key.VMM == "firecracker" || e.Key.VMM == "mantsana":
				row.Other = mergeServeCell(row.Other, sc)
			}
		}

		if !prof.Desktop {
			row.QEMUGUI = na
			row.THVKVMGUI = na
		}
		if diskBytes > 0 {
			row.DiskSize = bootcheck.FormatBytes(diskBytes)
		}
		if extBytes > 0 && extArchBytes > 0 {
			row.BootExtents = bootcheck.FormatBytes(extBytes) + " to boot"
			row.BootExtentsSub = "(" + bootcheck.FormatBytes(extArchBytes) + " zst)"
		} else if extBytes > 0 {
			row.BootExtents = bootcheck.FormatBytes(extBytes) + " to boot"
		} else if extArchBytes > 0 {
			row.BootExtentsSub = "(" + bootcheck.FormatBytes(extArchBytes) + " zst)"
		}
		if latestRec != nil {
			row.LatestVMM = latestRec.VMM + " " + latestRec.VMMVersion
			row.LatestHost = latestRec.Host
			if row.LatestHost == "" {
				row.LatestHost = latestRec.HostOS + "/" + latestRec.HostArch
			}
			row.LatestTested = latestRec.TestedAt.UTC().Format("2006-01-02 15:04Z")
		}
		if onlyNeedsVal && !needsVal {
			continue
		}
		if row.QEMU.State == "fail" || row.QEMUGUI.State == "fail" || row.QEMUDarwin.State == "fail" ||
			row.QEMUTCG.State == "fail" || row.THVKVM.State == "fail" || row.THVKVMGUI.State == "fail" ||
			row.THVWin.State == "fail" || row.THVMac.State == "fail" ||
			row.THVNitro.State == "fail" || row.Other.State == "fail" {
			row.RowClass = "row-fail"
		}
		pd.Rows = append(pd.Rows, row)
		pd.TotalImages++
	}
	return pd
}

func mergeServeCell(cur, next serveCell) serveCell {
	if cur.State == "na" || cur.State == "missing" {
		return next
	}
	detail := cur.Detail
	if next.Detail != "" && next.Detail != cur.Detail {
		detail = cur.Detail + "\n---\n" + next.Detail
	}
	if next.State == "fail" || (cur.State == "pass" && next.State == "stale") {
		next.Detail = detail
		return next
	}
	cur.Detail = detail
	return cur
}

func toServeCell(e bootcheck.CellEval) serveCell {
	switch e.State {
	case bootcheck.StateMissing:
		return serveCell{
			State:  "missing",
			Label:  "-",
			Detail: fmt.Sprintf("%s: never validated", e.Key.Label()),
		}
	case bootcheck.StateFail:
		return serveCell{
			State:  "fail",
			Label:  "FAIL",
			Detail: buildCellTooltip(e),
		}
	case bootcheck.StateStale:
		lbl := "stale"
		if e.Record != nil && e.Record.BootToSSHSec > 0 {
			lbl = fmt.Sprintf("%.1fs*", e.Record.BootToSSHSec)
		}
		return serveCell{
			State:  "stale",
			Label:  lbl,
			Detail: buildCellTooltip(e),
		}
	default:
		lbl := "PASS"
		if e.Record != nil && e.Record.BootToSSHSec > 0 {
			lbl = fmt.Sprintf("%.1fs", e.Record.BootToSSHSec)
		}
		return serveCell{
			State:  "pass",
			Label:  lbl,
			Detail: buildCellTooltip(e),
		}
	}
}

func buildCellTooltip(e bootcheck.CellEval) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s [%s]\n", e.Key.Label(), e.State)
	if e.Reason != "" {
		fmt.Fprintf(&b, "Reason: %s\n", e.Reason)
	}
	if r := e.Record; r != nil {
		if !r.TestedAt.IsZero() {
			fmt.Fprintf(&b, "Tested: %s\n", r.TestedAt.UTC().Format(time.RFC3339))
		}
		if r.VMMVersion != "" {
			fmt.Fprintf(&b, "VMM: %s %s\n", r.VMM, r.VMMVersion)
		}
		if r.Host != "" || r.HostOSVersion != "" {
			fmt.Fprintf(&b, "Host: %s (%s/%s, %s)\n", r.Host, r.HostOS, r.HostArch, r.HostOSVersion)
		}
		if r.BootToSSHSec > 0 || r.TotalSec > 0 {
			fmt.Fprintf(&b, "Timing: ssh=%.2fs total=%.2fs\n", r.BootToSSHSec, r.TotalSec)
		}
		if r.BootExtentsBytes > 0 || r.BootExtentsArchiveBytes > 0 {
			fmt.Fprintf(&b, "Boot extents: %s\n", formatExtentsSummary(r))
		}
		if r.ImageVersion != "" {
			if r.ImageChannel != "" {
				fmt.Fprintf(&b, "Image: %s (%s)\n", r.ImageVersion, r.ImageChannel)
			} else {
				fmt.Fprintf(&b, "Image: %s\n", r.ImageVersion)
			}
		}
		if r.ImageDigest != "" {
			fmt.Fprintf(&b, "Image digest: %s\n", r.ImageDigest)
		}
		if r.OStopiaCommit != "" {
			fmt.Fprintf(&b, "OStopia commit: %s\n", r.OStopiaCommit)
		}
		if r.Uname != "" {
			fmt.Fprintf(&b, "Guest: %s\n", r.Uname)
		}
		if r.Error != "" {
			fmt.Fprintf(&b, "Error: %s\n", r.Error)
		}
		if !r.LastPassAt.IsZero() {
			fmt.Fprintf(&b, "Last PASS: %s (%s)\n", r.LastPassAt.UTC().Format("2006-01-02 15:04Z"), r.LastPassVMMVersion)
		}
	}
	return strings.TrimSpace(b.String())
}

var bootcheckPageTmpl = template.Must(template.New("bootcheck").Parse(`<!doctype html>
<html lang="en">
<head>
<meta charset="utf-8">
<title>OStopia Bootcheck Matrix</title>
<style>
  :root { color-scheme: light dark; }
  body {
    font-family: -apple-system, BlinkMacSystemFont, "Segoe UI", Roboto, sans-serif;
    max-width: 1680px;
    margin: 18px auto;
    padding: 0 18px 48px;
    line-height: 1.4;
  }
  h1 { margin: 0 0 4px; font-size: 1.5rem; }
  .meta { color: #777; font-size: 0.86rem; margin-bottom: 12px; }
  .stats { display: flex; gap: 8px; flex-wrap: wrap; margin-bottom: 12px; }
  .stat {
    padding: 5px 11px;
    border-radius: 8px;
    border: 1px solid rgba(128,128,128,0.3);
    font-weight: 600;
    font-size: 0.86rem;
  }
  .filters {
    display: flex;
    gap: 8px;
    flex-wrap: wrap;
    align-items: center;
    padding: 10px 12px;
    border-radius: 8px;
    border: 1px solid rgba(128,128,128,0.28);
    background: rgba(128,128,128,0.06);
    margin-bottom: 14px;
    font-size: 0.84rem;
  }
  .filters input[type=text] {
    padding: 4px 7px;
    border-radius: 5px;
    border: 1px solid rgba(128,128,128,0.4);
    background: Canvas;
    color: CanvasText;
    font-family: ui-monospace, SFMono-Regular, Menlo, Consolas, monospace;
    font-size: 0.82rem;
    width: 115px;
  }
  .filters button {
    padding: 4px 10px;
    border-radius: 5px;
    border: 1px solid rgba(128,128,128,0.4);
    cursor: pointer;
    font-weight: 600;
  }
  table { width: 100%; border-collapse: collapse; font-size: 0.84rem; }
  th, td {
    text-align: left;
    padding: 6px 8px;
    border-bottom: 1px solid rgba(128,128,128,0.2);
    vertical-align: middle;
  }
  th {
    position: sticky;
    top: 0;
    background: Canvas;
    border-bottom: 2px solid rgba(128,128,128,0.4);
    font-weight: 700;
    white-space: nowrap;
  }
  code { font-family: ui-monospace, SFMono-Regular, Menlo, Consolas, monospace; font-size: 0.82rem; }
  .desc { color: #777; font-size: 0.78rem; }
  th.vcell { text-align: center; line-height: 1.25; }
  td.vcell { text-align: center; white-space: nowrap; min-width: 72px; }
  td.num { font-family: ui-monospace, SFMono-Regular, Menlo, Consolas, monospace; font-size: 0.79rem; white-space: nowrap; line-height: 1.3; }
  .ext-sub { color: #777; font-size: 0.74rem; }
  .badge {
    display: inline-block;
    padding: 2px 7px;
    border-radius: 5px;
    font-weight: 600;
    font-family: ui-monospace, SFMono-Regular, Menlo, Consolas, monospace;
    font-size: 0.78rem;
  }
  .b-pass { background: rgba(46, 160, 67, 0.2); color: #2ea043; border: 1px solid rgba(46, 160, 67, 0.45); }
  .b-stale { background: rgba(210, 153, 34, 0.22); color: #d29922; border: 1px solid rgba(210, 153, 34, 0.5); }
  .b-fail { background: rgba(248, 81, 73, 0.22); color: #f85149; border: 1px solid rgba(248, 81, 73, 0.5); }
  .b-missing { background: rgba(128, 128, 128, 0.14); color: #888; border: 1px solid rgba(128, 128, 128, 0.28); }
  .b-na { color: #777; opacity: 0.45; }
  .row-fail { background: rgba(248, 81, 73, 0.06); }
  .prov { font-size: 0.78rem; color: #777; white-space: nowrap; }
</style>
</head>
<body>
<h1>OStopia Bootcheck Matrix</h1>
<div class="meta">Source: <code>{{.Dir}}</code> &middot; Updated {{.Now}} &middot; <a href="/api/status.json">JSON API</a></div>

<div class="stats">
  <div class="stat">Images: {{.TotalImages}}</div>
  <div class="stat">Fresh PASS: {{.CellsPass}}</div>
  <div class="stat">Stale: {{.CellsStale}}</div>
  <div class="stat">Missing: {{.CellsMissing}}</div>
  <div class="stat">Failed: {{.CellsFail}}</div>
  <div class="stat">QEMU PASS: {{.QEMUPass}}</div>
  <div class="stat">thv-kvm PASS: {{.THVKVMPass}}</div>
  <div class="stat">thv-nitro PASS: {{.THVNitroPass}}</div>
</div>

<form class="filters" method="get" action="/">
  <label>since <input type="text" name="since" value="{{.Since}}" placeholder="7d or YYYY-MM-DD"></label>
  <label>since-thv <input type="text" name="since_thv" value="{{.SinceTHV}}" placeholder="commit/ver"></label>
  <label>since-qemu <input type="text" name="since_qemu" value="{{.SinceQEMU}}" placeholder="10.2.0"></label>
  <label>os <input type="text" name="os" value="{{.OSFilter}}" placeholder="linux,android"></label>
  <label>arch <input type="text" name="arch" value="{{.ArchFilter}}" placeholder="amd64,arm64"></label>
  <label><input type="checkbox" name="needs" value="1" {{if .OnlyNeedsVal}}checked{{end}}> needs validation only</label>
  <button type="submit">Filter</button>
  <a href="/">Reset</a>
</form>

<table>
  <thead>
    <tr>
      <th>Image</th>
      <th>Arch</th>
      <th>Disk /<br>boot extents</th>
      <th class="vcell">QEMU<br>Linux</th>
      <th class="vcell">QEMU<br>Linux GUI</th>
      {{if .ShowDarwinQ}}<th class="vcell">QEMU<br>macOS</th>{{end}}
      {{if .ShowQEMUTCG}}<th class="vcell">QEMU<br>TCG</th>{{end}}
      <th class="vcell">thv<br>Linux</th>
      <th class="vcell">thv<br>Linux GUI</th>
      {{if .ShowTHVWin}}<th class="vcell">thv<br>Windows</th>{{end}}
      {{if .ShowTHVMac}}<th class="vcell">thv<br>macOS</th>{{end}}
      <th class="vcell">thv<br>Nitro</th>
      <th class="vcell">Other</th>
      <th>Latest Provenance</th>
    </tr>
  </thead>
  <tbody>
  {{range .Rows}}
    <tr class="{{.RowClass}}">
      <td><code>{{.ID}}</code><div class="desc">{{.Desc}}</div></td>
      <td><code>{{.Arch}}</code></td>
      <td class="num">{{.DiskSize}}{{if .BootExtents}}<br><span class="ext-sub">{{.BootExtents}}</span>{{end}}{{if .BootExtentsSub}}<br><span class="ext-sub">{{.BootExtentsSub}}</span>{{end}}</td>
      <td class="vcell"><span class="badge b-{{.QEMU.State}}" title="{{.QEMU.Detail}}">{{.QEMU.Label}}</span></td>
      <td class="vcell"><span class="badge b-{{.QEMUGUI.State}}" title="{{.QEMUGUI.Detail}}">{{.QEMUGUI.Label}}</span></td>
      {{if $.ShowDarwinQ}}<td class="vcell"><span class="badge b-{{.QEMUDarwin.State}}" title="{{.QEMUDarwin.Detail}}">{{.QEMUDarwin.Label}}</span></td>{{end}}
      {{if $.ShowQEMUTCG}}<td class="vcell"><span class="badge b-{{.QEMUTCG.State}}" title="{{.QEMUTCG.Detail}}">{{.QEMUTCG.Label}}</span></td>{{end}}
      <td class="vcell"><span class="badge b-{{.THVKVM.State}}" title="{{.THVKVM.Detail}}">{{.THVKVM.Label}}</span></td>
      <td class="vcell"><span class="badge b-{{.THVKVMGUI.State}}" title="{{.THVKVMGUI.Detail}}">{{.THVKVMGUI.Label}}</span></td>
      {{if $.ShowTHVWin}}<td class="vcell"><span class="badge b-{{.THVWin.State}}" title="{{.THVWin.Detail}}">{{.THVWin.Label}}</span></td>{{end}}
      {{if $.ShowTHVMac}}<td class="vcell"><span class="badge b-{{.THVMac.State}}" title="{{.THVMac.Detail}}">{{.THVMac.Label}}</span></td>{{end}}
      <td class="vcell"><span class="badge b-{{.THVNitro.State}}" title="{{.THVNitro.Detail}}">{{.THVNitro.Label}}</span></td>
      <td class="vcell"><span class="badge b-{{.Other.State}}" title="{{.Other.Detail}}">{{.Other.Label}}</span></td>
      <td class="prov">{{if .LatestVMM}}<code>{{.LatestVMM}}</code> &middot; {{.LatestHost}} &middot; {{.LatestTested}}{{else}}-{{end}}</td>
    </tr>
  {{end}}
  </tbody>
</table>
</body>
</html>
`))
