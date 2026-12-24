package proxy

import (
	"fmt"
	"io"
)

// WriteMetrics writes the proxy's counters in the Prometheus text format.
func (p *Proxy) WriteMetrics(w io.Writer) {
	p.init()
	fmt.Fprintf(w, "idp_browser_proxy_requests_total{decision=\"allow\"} %d\nidp_browser_proxy_requests_total{decision=\"deny\"} %d\nidp_browser_proxy_live_renders %d\n",
		p.Allowed.Load(), p.Denied.Load(), p.Registry.Live())
	p.Sessions.writeMetrics(w)
}

func (g *Sessions) writeMetrics(w io.Writer) {
	unlock := g.lock()
	live, opened, refused, requests, bytes := g.live(), g.opened, g.refusedClosed, g.ceilReq, g.ceilByt
	unlock()
	fmt.Fprintf(w, "idp_browser_proxy_live_sessions %d\nidp_browser_proxy_session_windows_opened_total %d\nidp_browser_proxy_session_refused_while_closed_total %d\n"+
		"idp_browser_proxy_session_ceilings_total{limit=\"requests\"} %d\nidp_browser_proxy_session_ceilings_total{limit=\"bytes\"} %d\n",
		live, opened, refused, requests, bytes)
}
