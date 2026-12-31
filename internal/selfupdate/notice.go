package selfupdate

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const (
	noticeEvery   = 24 * time.Hour
	noticeTimeout = 2 * time.Second
)

// Notice prints one line to w when a newer release exists. It looks at most once
// a day, for release and go install builds, and says nothing on any failure.
// The day is kept as a file under cacheDir; when that cannot be written there is
// no check, or every start would make one. enabled is asked only when a check is due.
func (u *Updater) Notice(ctx context.Context, cacheDir string, enabled func() bool, w io.Writer) {
	if byWorkflow, byGoInstall := u.released(); !byWorkflow && !byGoInstall {
		return
	}
	stamp := filepath.Join(cacheDir, u.tool.Name, "update-check")
	if st, err := os.Stat(stamp); err == nil {
		if age := time.Since(st.ModTime()); age >= 0 && age < noticeEvery {
			return
		}
	}
	if !enabled() || os.MkdirAll(filepath.Dir(stamp), 0o700) != nil {
		return
	}
	// Written before the request, so that a failed one also waits a day.
	if os.WriteFile(stamp, []byte(time.Now().UTC().Format(time.RFC3339)+"\n"), 0o600) != nil {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, noticeTimeout)
	defer cancel()
	newest, err := u.Latest(ctx)
	current := strings.TrimPrefix(u.tool.Version, "v")
	if err != nil || !older(current, newest) {
		return
	}
	how := fmt.Sprintf("run '%s self-update'", u.tool.Name)
	if err := u.refusal(""); err != nil {
		how = err.Error()
	}
	_, _ = fmt.Fprintf(w, "%s %s is available, this is %s; %s\n", u.tool.Name, newest, current, how)
}
