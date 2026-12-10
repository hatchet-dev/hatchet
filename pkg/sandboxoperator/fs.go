package sandboxoperator

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"strings"
	"time"
)

type fsFile struct {
	Path      string `json:"path"`
	Content   string `json:"content"`
	StagedKey string `json:"stagedKey"`
}

type fsInput struct {
	Path    string   `json:"path"`
	NewPath string   `json:"newPath"`
	Depth   int      `json:"depth"`
	Files   []fsFile `json:"files"`
}

type fsFailure struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

func (f *fsFailure) Error() string { return f.Message }

func failf(code, format string, args ...any) *fsFailure {
	return &fsFailure{Code: code, Message: fmt.Sprintf(format, args...)}
}

func localPath(p string) (string, error) {
	p = path.Clean(p)
	if p != "." && !fs.ValidPath(p) {
		return "", failf("invalid_path", "path %q must be relative to the workspace and stay inside it", p)
	}
	return p, nil
}

const escapeExit = 86

const confine = `w=$1; t=$2; shift 2
p=$t
while [ ! -e "$p" ]; do
  case $p in .|/) break;; esac
  p=$(dirname -- "$p")
done
r=$(readlink -f -- "$p") || exit 86
case $r in "$w"|"$w"/*) ;; *) exit 86;; esac
exec "$@"`

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func confined(workdir, target string, argv ...string) string {
	parts := []string{"sh", "-c", shellQuote(confine), "sh", shellQuote(workdir), shellQuote(target)}
	for _, a := range argv {
		parts = append(parts, shellQuote(a))
	}
	return strings.Join(parts, " ")
}

func mustRun(ctx context.Context, d Provider, inst Instance, cmd string) error {
	res, err := d.Exec(ctx, inst, cmd, time.Minute)
	if err != nil {
		return err
	}
	if res.ExitCode == escapeExit {
		return failf("invalid_path", "path resolves outside the workspace")
	}
	if res.ExitCode != 0 {
		return failf("invalid", "%s", strings.TrimSpace(res.Stderr))
	}
	return nil
}

func runFS(ctx context.Context, d Provider, inst Instance, fn string, in fsInput, maxBytes int64) (out map[string]any, mutated bool, err error) {
	w := d.Workdir()
	p, err := localPath(in.Path)
	if err != nil && fn != FsPrefix+"write" {
		return nil, false, err
	}
	switch strings.TrimPrefix(fn, FsPrefix) {
	case "read":
		e, err := d.Stat(ctx, inst, p)
		if err != nil {
			return nil, false, err
		}
		if e.Type == "dir" {
			return nil, false, failf("is_a_directory", "%q is a directory", p)
		}
		if e.Size > maxBytes {
			return nil, false, failf("too_large", "%q is %d bytes; read accepts up to %d", p, e.Size, maxBytes)
		}
		b, err := d.Read(ctx, inst, p, maxBytes)
		if err != nil {
			return nil, false, err
		}
		return map[string]any{"content": base64.StdEncoding.EncodeToString(b)}, false, nil
	case "write":
		entries := []Entry{}
		total := 0
		for _, f := range in.Files {
			fp, err := localPath(f.Path)
			if err != nil {
				return nil, len(entries) > 0, err
			}
			if f.StagedKey != "" {
				return nil, len(entries) > 0, failf("staging_failed", "staged uploads are not supported on this provider")
			}
			b, err := base64.StdEncoding.DecodeString(f.Content)
			if err != nil {
				return nil, len(entries) > 0, failf("invalid_content", "content of %q is not base64", fp)
			}
			if total += len(b); int64(total) > maxBytes {
				return nil, len(entries) > 0, failf("too_large", "write accepts up to %d bytes per call", maxBytes)
			}
			if err := d.Write(ctx, inst, fp, b); err != nil {
				return nil, len(entries) > 0, err
			}
			e, err := d.Stat(ctx, inst, fp)
			if err != nil {
				return nil, true, err
			}
			entries = append(entries, e)
		}
		return map[string]any{"entries": entries}, true, nil
	case "list":
		entries, err := d.List(ctx, inst, p, max(in.Depth, 1))
		if err != nil {
			return nil, false, err
		}
		return map[string]any{"entries": entries}, false, nil
	case "stat":
		e, err := d.Stat(ctx, inst, p)
		if errors.Is(err, ErrNotFound) {
			return map[string]any{"entry": nil}, false, nil
		}
		if err != nil {
			return nil, false, err
		}
		return map[string]any{"entry": e}, false, nil
	case "mkdir":
		if _, err := d.Stat(ctx, inst, p); err == nil {
			return map[string]any{"created": false}, false, nil
		}
		if err := mustRun(ctx, d, inst, confined(w, p, "mkdir", "-p", "--", p)); err != nil {
			return nil, false, err
		}
		return map[string]any{"created": true}, true, nil
	case "rename", "copy":
		np, err := localPath(in.NewPath)
		if err != nil {
			return nil, false, err
		}
		if _, err := d.Stat(ctx, inst, p); err != nil {
			return nil, false, err
		}
		op := []string{"mv", "-T", "--", p, np}
		if fn == FsPrefix+"copy" {
			op = []string{"cp", "-aT", "--", p, np}
		}
		if err := mustRun(ctx, d, inst, confined(w, path.Dir(np), "mkdir", "-p", "--", path.Dir(np))); err != nil {
			return nil, false, err
		}
		if err := mustRun(ctx, d, inst, confined(w, path.Dir(p), "sh", "-c", confine, "sh", w, np)+" "+strings.Join(quoteAll(op), " ")); err != nil {
			return nil, true, err
		}
		e, err := d.Stat(ctx, inst, np)
		if err != nil {
			return nil, true, err
		}
		return map[string]any{"entry": e}, true, nil
	case "remove":
		if p == "." {
			return nil, false, failf("invalid_path", "cannot remove the workspace root")
		}
		if err := mustRun(ctx, d, inst, confined(w, path.Dir(p), "rm", "-rf", "--", p)); err != nil {
			return nil, false, err
		}
		return map[string]any{}, true, nil
	case "download", "upload", "presign":
		return nil, false, failf("invalid", "%s is not supported on this provider; files travel inline up to the provider limit", fn)
	}
	return nil, false, fmt.Errorf("unknown sandbox fn %q", fn)
}

func quoteAll(argv []string) []string {
	out := make([]string, len(argv))
	for i, a := range argv {
		out[i] = shellQuote(a)
	}
	return out
}

func fsTurn(ctx context.Context, d Provider, inst Instance, fn string, raw json.RawMessage, maxBytes int64) (out map[string]any, mutated bool, err error) {
	var in fsInput
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &in); err != nil {
			return nil, false, err
		}
	}
	out, mutated, err = runFS(ctx, d, inst, fn, in, maxBytes)
	if err == nil {
		return out, mutated, nil
	}
	var failure *fsFailure
	switch {
	case errors.As(err, &failure):
	case errors.Is(err, ErrNotFound):
		failure = failf("not_found", "%v", err)
	default:
		return nil, mutated, err
	}
	return map[string]any{"error": failure}, mutated, nil
}
