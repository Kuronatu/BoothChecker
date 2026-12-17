package logging

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/Kuronatu/BoothChecker/internal/config"
)

const timeFormat = "2006-01-02 15:04:05"

// Logger wraps slog.Logger and owns any attached syslog connection so it can be
// closed cleanly on shutdown.
type Logger struct {
	*slog.Logger
	closer io.Closer
}

func (l *Logger) Close() error {
	if l != nil && l.closer != nil {
		return l.closer.Close()
	}
	return nil
}

// WithOrder returns a child *slog.Logger tagged with the given order number,
// matching the legacy [order_num] log column without thread-local state.
func WithOrder(logger *slog.Logger, orderNum string) *slog.Logger {
	if logger == nil {
		return slog.Default()
	}
	return logger.With("order_num", orderNum)
}

func New(syslogCfg config.SyslogConfig, level slog.Level) *Logger {
	return NewWithWriter(os.Stdout, syslogCfg, level)
}

func NewWithWriter(w io.Writer, syslogCfg config.SyslogConfig, level slog.Level) *Logger {
	h := &handler{
		out:   w,
		level: level,
		mu:    &sync.Mutex{},
	}
	slogger := slog.New(h)
	l := &Logger{Logger: slogger}

	if syslogCfg.Enabled {
		addr := strings.TrimSpace(syslogCfg.Address)
		if addr == "" {
			slogger.Warn("Syslog logging enabled but no address configured; skipping syslog setup.")
			return l
		}
		port, err := syslogCfg.Port()
		if err != nil {
			slogger.Warn("Invalid syslog port; skipping syslog setup.", "error", err)
			return l
		}
		target := net.JoinHostPort(addr, fmt.Sprintf("%d", port))
		conn, err := net.DialTimeout("udp", target, 5*time.Second)
		if err != nil {
			slogger.Error("Failed to initialize syslog writer", "address", target, "error", err)
			return l
		}
		h.mu.Lock()
		h.syslog = conn
		h.mu.Unlock()
		l.closer = conn
		slogger.Info(fmt.Sprintf("Syslog logging enabled: sending logs to %s:%d", addr, port))
	}

	return l
}

type handler struct {
	out      io.Writer
	syslog   net.Conn
	level    slog.Level
	mu       *sync.Mutex
	orderNum string
	attrs    []slog.Attr
}

func (h *handler) Enabled(_ context.Context, level slog.Level) bool {
	return level >= h.level
}

func (h *handler) Handle(_ context.Context, r slog.Record) error {
	orderNum := h.orderNum
	var extra []string

	appendAttr := func(a slog.Attr) {
		a.Value = a.Value.Resolve()
		if a.Equal(slog.Attr{}) {
			return
		}
		if a.Key == "order_num" {
			orderNum = a.Value.String()
			return
		}
		extra = append(extra, fmt.Sprintf("%s=%v", a.Key, a.Value.Any()))
	}

	for _, a := range h.attrs {
		appendAttr(a)
	}
	r.Attrs(func(a slog.Attr) bool {
		appendAttr(a)
		return true
	})

	if orderNum == "" {
		orderNum = "main"
	}

	ts := r.Time
	if ts.IsZero() {
		ts = time.Now()
	}

	msg := r.Message
	if len(extra) > 0 {
		msg = msg + " (" + strings.Join(extra, ", ") + ")"
	}

	line := fmt.Sprintf("[%s] - [%s] - [%s] - %s", ts.Format(timeFormat), levelString(r.Level), orderNum, msg)

	h.mu.Lock()
	defer h.mu.Unlock()

	if h.out != nil {
		_, _ = fmt.Fprintln(h.out, line)
	}
	if h.syslog != nil {
		// RFC 3164 user-level facility (1 << 3 = 8) + severity, matching Python SysLogHandler.
		pri := 8 + syslogSeverity(r.Level)
		_, _ = fmt.Fprintf(h.syslog, "<%d>%s\x00", pri, line)
	}
	return nil
}

func (h *handler) WithAttrs(attrs []slog.Attr) slog.Handler {
	clone := &handler{
		out:      h.out,
		syslog:   h.syslog,
		level:    h.level,
		mu:       h.mu,
		orderNum: h.orderNum,
		attrs:    make([]slog.Attr, len(h.attrs), len(h.attrs)+len(attrs)),
	}
	copy(clone.attrs, h.attrs)
	for _, a := range attrs {
		if a.Key == "order_num" {
			clone.orderNum = a.Value.String()
		} else {
			clone.attrs = append(clone.attrs, a)
		}
	}
	return clone
}

func (h *handler) WithGroup(_ string) slog.Handler {
	return h
}

func levelString(l slog.Level) string {
	switch {
	case l >= slog.LevelError:
		return "ERROR"
	case l >= slog.LevelWarn:
		return "WARNING"
	case l >= slog.LevelInfo:
		return "INFO"
	default:
		return "DEBUG"
	}
}

func syslogSeverity(l slog.Level) int {
	switch {
	case l >= slog.LevelError:
		return 3 // LOG_ERR
	case l >= slog.LevelWarn:
		return 4 // LOG_WARNING
	case l >= slog.LevelInfo:
		return 6 // LOG_INFO
	default:
		return 7 // LOG_DEBUG
	}
}
