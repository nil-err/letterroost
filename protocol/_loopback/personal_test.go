package main

import (
	"context"
	"crypto/rand"
	"encoding/base32"
	"encoding/base64"
	"fmt"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"example.org/server/internal/archive"
	"example.org/server/internal/auth"
	"example.org/server/internal/clientapi"
	"example.org/server/internal/db"
	"example.org/server/internal/httpapi"
	"example.org/server/internal/storage"
)

func TestIndependentPersonal(t *testing.T) {
	ctx := t.Context()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	path, dir := t.TempDir()+"/source.sqlite", t.TempDir()
	writer, err := db.Open(ctx, path)
	must(err)
	defer writer.Close()
	account := &db.Account{ID: "fixture", Name: "Synthetic", Email: syntheticSelf}
	must(db.CreateAccount(ctx, writer.DB(), account))
	source, err := db.OpenClientSource(ctx, path)
	must(err)
	defer source.Close()
	state, err := openPilotState(ctx, dir, "fixture", account, path)
	must(err)
	defer state.Close()
	files, err := storage.NewManager(dir + "/pilot")
	must(err)
	defer files.Close()
	random := func(n int) []byte { b := make([]byte, n); _, err := rand.Read(b); must(err); return b }
	sessions, err := auth.NewSessionManager(random(32))
	must(err)
	password := base64.RawURLEncoding.EncodeToString(random(24))
	hash, err := auth.HashPassword(password)
	must(err)
	seed := base32.StdEncoding.EncodeToString(random(20))
	// No provider or outbound transport. Only the temporary account is visible.
	personal := &clientapi.Personal{Address: account.Email, Source: source, Check: func(context.Context) error { return nil }}
	cfg := httpapi.Config{AdminUser: "fixture", AdminPasswordHash: hash, AdminTOTPSecret: seed,
		ClientV1: &clientapi.Config{Instance: "Fixture", ClientID: clientapi.IOSClient, ClientName: "iOS", RedirectURI: clientapi.IOSCallback, Accounts: []string{account.ID}, Personal: personal}}
	api, err := httpapi.NewServer(state, files, nil, archive.NewEngine(state, files), nil, nil, sessions, nil, cfg)
	must(err)
	server := httptest.NewUnstartedServer(nil)
	base, err := pilotBase("https://" + server.Listener.Addr().String() + "/hub/")
	must(err)
	server.Config.Handler = personalHandler(base, api)
	server.StartTLS()
	defer server.Close()
	otp, err := auth.GenerateTOTP(seed, time.Now())
	must(err)
	cmd := exec.CommandContext(ctx, "python3", "-B", os.Getenv("CLIENT_SCRIPT"), "personal")
	cmd.Stdin = strings.NewReader(fmt.Sprintf("%s %s\n%s %s\n", server.URL, base64.StdEncoding.EncodeToString(server.Certificate().Raw), password, otp))
	cmd.Stderr = os.Stderr
	must(cmd.Run())
}
