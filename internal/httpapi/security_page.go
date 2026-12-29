package httpapi

import (
	"database/sql"
	"encoding/base64"
	"html/template"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/nil-err/letterroost/internal/auth"
	"rsc.io/qr"
)

var securityTemplate = template.Must(template.New("security").Parse(`<!doctype html>
<html lang="zh-CN"><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1">
<title>安全设置 · 信巢</title>
<style>
body{margin:0;background:#f5f7fa;color:#182230;font:16px/1.6 system-ui}
main{max-width:28rem;margin:5vh auto;padding:1.5rem;background:white;border-radius:16px}
nav{display:flex;justify-content:space-between}a{color:#175cd3}h1{font-size:1.5rem}
input,button{font:inherit;padding:.6rem;border:1px solid #98a2b3;border-radius:8px}
input{box-sizing:border-box;width:100%;margin:.3rem 0 1rem}button{background:#175cd3;color:white;cursor:pointer}
button+button{background:white;color:#344054}small{color:#475467}img{display:block;margin:auto;max-width:100%}
code{overflow-wrap:anywhere}strong{color:#b42318}
</style><main><nav><a href="../../">返回工作台</a>
<a href="../../source.tar.gz" download>源码 · AGPL</a></nav>
<h1>安全设置 · 信巢</h1>
<p>{{.User}} · 动态码{{if .Enabled}}已启用{{else}}未启用{{end}}</p>
{{if .Done}}<p>验证器已更新。所有 Web 会话已失效，请等下一组动态码再登录。</p>
<a href="../../">重新登录</a>
{{else}}
{{if .Message}}<p role="alert"><strong>{{.Message}}</strong></p>{{end}}
<form method="post" autocomplete="off">
<input type="hidden" name="csrf" value="{{.CSRF}}">
{{if .ID}}
<input type="hidden" name="id" value="{{.ID}}">
{{if .QR}}
<p>请在 5 分钟内用新验证器扫码，或手动输入下方密钥。请勿分享、截图或提前删除旧条目。</p>
<img src="{{.QR}}" alt="新验证器二维码">
<code>{{.Secret}}</code>
{{end}}
<p>验证通过后才生效。{{if .Enabled}}在此之前仍使用旧验证器。{{end}}</p>
<label>新验证器的六位动态码<input required name="new_code" inputmode="numeric" pattern="[0-9]{6}" autocomplete="one-time-code"></label>
<button name="action" value="confirm">确认绑定</button>
<button name="action" value="cancel" formnovalidate>取消</button>
{{else}}
<p>重新验证身份后生成新密钥。</p>
<label>当前密码<input required type="password" name="password" autocomplete="current-password"></label>
{{if .Enabled}}<label>旧验证器的动态码<br><small>登录用过的码不能重复使用，请等待下一组。</small>
<input required name="old_code" inputmode="numeric" pattern="[0-9]{6}" autocomplete="one-time-code"></label>{{end}}
<button name="action" value="start">{{if .Enabled}}更换{{else}}绑定{{end}}验证器</button>
{{end}}</form>
<p><small>使用六位动态码，每 30 秒更新。请开启设备自动校时。旧设备遗失且没有验证器备份时，无法在线换绑。</small></p>
{{end}}</main></html>`))

type securityView struct {
	User, CSRF, Message, ID, Secret string
	Enabled, Done                   bool
	QR                              template.URL
}

func (s *Server) securityPage(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "strict-origin")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; img-src data:; frame-ancestors 'none'; form-action 'self'; base-uri 'none'")
	v := securityView{User: s.cfg.AdminUser}
	if r.Method == "POST" {
		s.writes.Lock()
		defer s.writes.Unlock()
	}
	claims, err := s.authenticate(r)
	if err != nil {
		if r.Method == "GET" {
			w.Header().Set("Location", "../../")
			w.WriteHeader(303)
			return
		}
		writeError(w, 401, "unauthorized")
		return
	}
	v.CSRF = claims.Nonce
	if r.URL.RawQuery != "" {
		writeError(w, 400, "invalid request")
		return
	}
	status := 200
	if r.Method == "POST" {
		r.Body = http.MaxBytesReader(w, r.Body, 8192)
		if len(r.Header.Values("Origin")) != 1 || r.Header.Get("Origin") == "" || r.ParseForm() != nil || r.PostForm.Get("csrf") != claims.Nonce {
			writeError(w, 403, "invalid form")
			return
		}
		status = s.updateFactor(r, r.PostForm, claims, &v)
		if v.Done {
			s.sessions.ClearCookie(w, r)
		}
	} else {
		v.Enabled = s.totpRequired()
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	_ = securityTemplate.Execute(w, v)
}

func (s *Server) updateFactor(r *http.Request, form url.Values, c *session, v *securityView) int {
	a := s.factor
	a.mu.Lock()
	defer a.mu.Unlock()
	fail := func(status int, message string) int { v.Message = message; return status }
	unavailable := func() int { return fail(503, "安全设置暂不可用，请重新登录核对状态。") }
	f, err := a.read()
	if err != nil {
		return unavailable()
	}
	if c.Epoch != f.Epoch || s.now().Unix() >= c.ExpiresAt {
		return fail(401, "会话已过期，请重新登录。")
	}
	v.Enabled = f.Secret != ""
	if a.pending != nil && !s.now().Before(a.pending.expires) {
		a.pending = nil
	}
	action := form.Get("action")
	if action != "cancel" {
		if ok, _ := a.attempts.Allow("settings"); !ok {
			return fail(429, "尝试次数过多，请在 5 分钟后重试。")
		}
	}
	switch action {
	case "start":
		ok, err := auth.VerifyPassword(form.Get("password"), s.cfg.AdminPasswordHash)
		if err != nil {
			return unavailable()
		}
		if ok && v.Enabled {
			ok, err = s.consume(f, form.Get("old_code"))
			if err != nil {
				return unavailable()
			}
		}
		if !ok {
			a.attempts.RecordFailure("settings")
			return fail(403, "密码或动态码错误，或动态码已使用。")
		}
		p := &enrollment{session: c.Nonce, epoch: c.Epoch, id: randomBase32(), secret: randomBase32(), expires: s.now().Add(5 * time.Minute)}
		issuer := "LetterRoost"

		// Keep each scan distinct so an authenticator won't overwrite a
		// working entry before the replacement has been confirmed.
		label := strings.ReplaceAll(v.User, ":", "-") + " (" + p.id[:6] + ")"
		uri := "otpauth://totp/" + url.PathEscape(issuer+":"+label) + "?secret=" + p.secret + "&issuer=" + url.PathEscape(issuer) + "&algorithm=SHA1&digits=6&period=30"
		code, err := qr.Encode(uri, qr.M)
		if err != nil {
			return unavailable()
		}
		v.QR = template.URL("data:image/png;base64," + base64.StdEncoding.EncodeToString(code.PNG()))
		v.ID, v.Secret = p.id, p.secret
		p.secret, err = a.cipher.EncryptBound([]byte(p.secret), []byte(p.id))
		if err != nil {
			return unavailable()
		}
		a.pending = p
		return 200
	case "confirm", "cancel":
		p := a.pending
		if p == nil || p.api || p.session != c.Nonce || p.epoch != f.Epoch || p.id != form.Get("id") {
			return fail(409, "本次绑定已失效，请重新开始。")
		}
		if action == "cancel" {
			a.pending = nil
			v.Message = "已取消，原设置未变。"
			return 200
		}
		secret, err := a.cipher.DecryptBound(p.secret, []byte(p.id))
		if err != nil {
			return unavailable()
		}
		step, ok := auth.MatchTOTP(string(secret), form.Get("new_code"), s.now())
		if !ok {
			a.attempts.RecordFailure("settings")
			v.ID = p.id
			return fail(400, "新动态码错误，请核对后重试，或取消后重新扫码。")
		}
		if err := s.changeFactor(r, c, "", func(f *factorState, tx *sql.Tx) error {
			now := s.now().UTC()
			f.Secret, f.LastStep, f.ConfirmedAt = string(secret), step, &now
			_, err := s.replaceRecovery(tx, false)
			return err
		}); err != nil {
			return unavailable()
		}
		a.pending = nil
		s.audit(r, c, "totp_enable", "")
		v.Done, v.Enabled = true, true
		return 200
	default:
		return fail(400, "请求无效。")
	}
}
