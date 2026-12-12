package httpapi

import (
	"bufio"
	"encoding/base64"
	"fmt"
	"os"
	"os/exec"
	"testing"
)

func TestIndependentClient(t *testing.T) {
	p := startPilot(t, false, true)
	p.receive("a", "Snapshot")
	cmd := exec.CommandContext(t.Context(), "python3", "-B", os.Getenv("CLIENT_SCRIPT"))
	cmd.Stderr = os.Stderr
	input, err := cmd.StdinPipe()
	mustV1(t, err)
	output, err := cmd.StdoutPipe()
	mustV1(t, err)
	mustV1(t, cmd.Start())
	fmt.Fprintln(input, p.server.URL, base64.StdEncoding.EncodeToString(p.server.Certificate().Raw))
	lines := bufio.NewScanner(output)
	for lines.Scan() {
		if lines.Text() != "receive" {
			t.Fatal("unexpected fixture request")
		}
		p.receive("a", "Increment")
		fmt.Fprintln(input, "ok")
	}
	mustV1(t, lines.Err())
	mustV1(t, cmd.Wait())
}
