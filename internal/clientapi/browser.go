package clientapi

import (
	"html/template"
	"net/http"
	"strings"

	"rsc.io/qr"
)

func browser(r *http.Request) bool { return strings.Contains(r.Header.Get("Accept"), "text/html") }

var devicesPage = template.Must(template.New("devices").Parse(`<!doctype html><meta charset=utf-8>
<title>LetterRoost · 信巢</title><a download href="../source.tar.gz">源码 / Source · AGPL-3.0-only</a><h1>{{.instance}} · Devices / 设备</h1>
<form method="post" action="pair"><select name="account_id">{{range .accounts}}<option>{{.}}</option>{{end}}</select>
<button>显示配对码 / Show QR</button></form>
<p><a href="devices">刷新 / Refresh</a></p>
{{range .pending}}<p><a href="review?id={{.}}">核对配对请求 / Review pairing</a></p>{{end}}
{{range .items}}<h2>{{.client}} · {{.account_id}}</h2>
<p>{{.device_id}} · {{.scopes}} · {{.last_access}}</p>
<form method="post" action="revoke"><input type="hidden" name="device_id" value="{{.device_id}}">
<button>撤销 / Revoke</button></form>
<form method="get" action="send"><input type="hidden" name="device_id" value="{{.device_id}}">
<label>草稿 / Draft ID <input name="draft_id" required></label><button>核对 / Review</button></form>{{end}}`))
var phonePage = template.Must(template.New("phone").Parse(`<!doctype html><meta charset=utf-8><title>LetterRoost</title><a download href="../source.tar.gz">源码 / Source · AGPL-3.0-only</a>
<h1>{{.instance}} · {{.client}}</h1><p>{{.account_id}} · {{.scopes}}</p>
<h2>{{.compare}}</h2><p>请在 Web 核对并确认 / Compare and approve in Web</p>
<a href="../client-web/continue?id={{.continue}}">继续 / Continue</a>`))

func render(w http.ResponseWriter, t *template.Template, j J) {
	// Chromium sends Origin: null for form POSTs under no-referrer.
	// Keep the origin for CSRF validation without disclosing paths or queries.
	w.Header().Set("Referrer-Policy", "strict-origin")
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	t.Execute(w, j)
}
func showCode(w http.ResponseWriter, ref string) {
	code, e := qr.Encode(ref, qr.M)
	if e != nil {
		fail(w, 500)
		return
	}
	w.Header().Set("Content-Type", "image/png")
	w.Write(code.PNG())
}
