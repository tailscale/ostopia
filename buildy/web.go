// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

package buildy

import (
	"context"
	"encoding/json"
	"fmt"
	"html/template"
	"net"
	"net/http"
	"time"
)

var webPageTmpl = template.Must(template.New("status").Funcs(template.FuncMap{
	"fmtDur": func(sec float64) string {
		if sec <= 0 {
			return "-"
		}
		return (time.Duration(sec * float64(time.Second))).Round(100 * time.Millisecond).String()
	},
	"fmtCPU": func(pct float64) string {
		if pct < 0.5 {
			return "-"
		}
		return fmt.Sprintf("%.0f%%", pct)
	},
}).Parse(`<!DOCTYPE html>
<html>
<head>
<meta charset="utf-8">
<title>buildy status</title>
<meta http-equiv="refresh" content="2">
<style>
body { font-family: ui-monospace, SFMono-Regular, Menlo, monospace; margin: 1.5rem; background: #111; color: #eee; }
h1 { font-size: 1.2rem; margin: 0 0 0.5rem 0; }
.meta { color: #999; margin-bottom: 1rem; }
table { border-collapse: collapse; width: 100%; }
th, td { text-align: left; padding: 0.4rem 0.6rem; border-bottom: 1px solid #2a2a2a; vertical-align: top; }
th { color: #aaa; font-weight: 600; }
.state-running, .state-materializing { color: #6cf; font-weight: bold; }
.state-done, .state-local-hit, .state-remote-hit { color: #6d6; }
.state-failed { color: #f66; font-weight: bold; }
.state-pending, .state-blocked { color: #888; }
pre.tail { margin: 0.25rem 0 0 0; padding: 0.4rem; background: #1b1b1b; color: #bbb; font-size: 0.85em; overflow-x: auto; max-height: 10rem; }
.err { color: #f88; }
</style>
</head>
<body>
<h1>buildy: {{.Phase}}</h1>
<div class="meta">channel={{.Channel}} | elapsed={{fmtDur .ElapsedSec}}{{if .Error}} | <span class="err">{{.Error}}</span>{{end}}</div>
<table>
<thead><tr><th>Target</th><th>State</th><th>Elapsed</th><th>CPU</th><th>Hash</th><th>Details</th></tr></thead>
<tbody>
{{range .Targets}}
<tr>
  <td><strong>{{.Name}}</strong><br><span style="color:#888">{{.Desc}}</span></td>
  <td class="state-{{.State}}">{{.State}}</td>
  <td>{{fmtDur .ElapsedSec}}</td>
  <td>{{fmtCPU .CPUPercent}}</td>
  <td>{{.InputHash}}</td>
  <td>
    {{if .Step}}<div>{{.Step}}</div>{{end}}
    {{if .Error}}<div class="err">{{.Error}}</div>{{end}}
    {{if .Tail}}<pre class="tail">{{range .Tail}}{{.}}
{{end}}</pre>{{end}}
  </td>
</tr>
{{end}}
</tbody>
</table>
</body>
</html>
`))

// StatusHandler returns an http.Handler serving the live HTML status dashboard
// at "/" and JSON status at "/api/status".
func (s *statusReporter) StatusHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		snap := s.Snapshot()
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_ = webPageTmpl.Execute(w, snap)
	})
	mux.HandleFunc("/api/status", func(w http.ResponseWriter, r *http.Request) {
		snap := s.Snapshot()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(snap)
	})
	return mux
}

// startWebServer listens on addr and serves s.StatusHandler() until stop is called.
func startWebServer(addr string, s *statusReporter) (listenAddr string, stop func(), err error) {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return "", nil, err
	}
	srv := &http.Server{Handler: s.StatusHandler()}
	go func() {
		_ = srv.Serve(ln)
	}()
	stop = func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
	}
	return ln.Addr().String(), stop, nil
}
