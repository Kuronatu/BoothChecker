package logging

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/Kuronatu/BoothChecker/internal/config"
)

func TestLoggerFormatsOrderContextAndSyslog(t *testing.T) {
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("ListenPacket: %v", err)
	}
	defer pc.Close()

	udpAddr := pc.LocalAddr().(*net.UDPAddr)
	portRaw, _ := json.Marshal(udpAddr.Port)

	var buf bytes.Buffer
	l := NewWithWriter(&buf, config.SyslogConfig{
		Enabled: true,
		Address: "127.0.0.1",
		PortRaw: portRaw,
	}, slog.LevelInfo)
	defer l.Close()

	WithOrder(l.Logger, "ORDER-123").Warn("check failed", "reason", "timeout")

	if !strings.Contains(buf.String(), "[WARNING] - [ORDER-123] - check failed (reason=timeout)") {
		t.Fatalf("unexpected console output: %q", buf.String())
	}

	_ = pc.SetReadDeadline(time.Now().Add(2 * time.Second))
	pkt := make([]byte, 2048)
	n, _, err := pc.ReadFrom(pkt)
	if err != nil {
		t.Fatalf("syslog packet not received: %v", err)
	}
	got := string(pkt[:n])
	// First packet may be "Syslog logging enabled", read until we see ORDER-123.
	if !strings.Contains(got, "ORDER-123") {
		n, _, err = pc.ReadFrom(pkt)
		if err != nil {
			t.Fatalf("second syslog packet not received: %v", err)
		}
		got = string(pkt[:n])
	}
	if !strings.HasPrefix(got, "<12>") || !strings.Contains(got, "[ORDER-123] - check failed") {
		t.Fatalf("unexpected syslog payload: %q", got)
	}
}
