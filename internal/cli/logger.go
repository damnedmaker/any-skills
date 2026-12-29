package cli

import (
	"io"
	"log"
	"log/slog"
)

// NewLogger builds the stderr logger; level is debug|info|warn|error, format text|json.
func NewLogger(w io.Writer, level, format string) *slog.Logger {
	var lv slog.Level
	if err := lv.UnmarshalText([]byte(level)); err != nil {
		lv = slog.LevelInfo
	}
	opts := &slog.HandlerOptions{Level: lv}
	if format == "json" {
		return slog.New(slog.NewJSONHandler(w, opts))
	}
	return slog.New(slog.NewTextHandler(w, opts))
}

// setDefaultLogger makes l the slog default, which packages without a logger of
// their own write to. The std log package is left as it was: slog.SetDefault
// would also point it at l, dropping what net/http logs there above level info.
func setDefaultLogger(l *slog.Logger) {
	out, flags := log.Writer(), log.Flags()
	slog.SetDefault(l)
	log.SetOutput(out)
	log.SetFlags(flags)
}
