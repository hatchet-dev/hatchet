package shellfs

import (
	"context"
	"fmt"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/hatchet-dev/hatchet/pkg/sandboxoperator"
)

type Exec func(ctx context.Context, cmd string, timeout time.Duration) (sandboxoperator.CommandOutput, error)

const execTimeout = time.Minute

func Quote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func rel(workdir, full string) string {
	if full == workdir {
		return "."
	}
	return strings.TrimPrefix(full, workdir+"/")
}

func entry(workdir, full, kind, size, mode, mtime string) sandboxoperator.Entry {
	e := sandboxoperator.Entry{Name: path.Base(full), Path: rel(workdir, full), Type: "file"}
	if kind == "directory" || kind == "d" {
		e.Type = "dir"
	}
	e.Size, _ = strconv.ParseInt(size, 10, 64)
	if m, err := strconv.ParseUint(mode, 8, 32); err == nil {
		e.Mode = uint32(m)
		e.Permissions = fmt.Sprintf("%04o", m)
	}
	if sec, err := strconv.ParseFloat(mtime, 64); err == nil {
		t := time.Unix(int64(sec), 0).UTC()
		e.ModifiedTime = &t
	}
	return e
}

func Stat(ctx context.Context, run Exec, workdir, p string) (sandboxoperator.Entry, error) {
	full := path.Join(workdir, p)
	out, err := run(ctx, "stat -c '%F|%s|%a|%Y' -- "+Quote(full), execTimeout)
	if err != nil {
		return sandboxoperator.Entry{}, err
	}
	if out.ExitCode != 0 {
		if strings.Contains(out.Stderr, "No such file") {
			return sandboxoperator.Entry{}, sandboxoperator.ErrNotFound
		}
		return sandboxoperator.Entry{}, fmt.Errorf("stat %s: %s", p, strings.TrimSpace(out.Stderr))
	}
	f := strings.SplitN(strings.TrimSpace(out.Stdout), "|", 4)
	if len(f) != 4 {
		return sandboxoperator.Entry{}, fmt.Errorf("stat %s: unexpected output %q", p, out.Stdout)
	}
	return entry(workdir, full, f[0], f[1], f[2], f[3]), nil
}

func List(ctx context.Context, run Exec, workdir, p string, depth int) ([]sandboxoperator.Entry, error) {
	full := path.Join(workdir, p)
	cmd := fmt.Sprintf("find %s -mindepth 1 -maxdepth %d -printf '%%y|%%s|%%m|%%T@|%%p\\0'", Quote(full), max(depth, 1))
	out, err := run(ctx, cmd, execTimeout)
	if err != nil {
		return nil, err
	}
	if out.ExitCode != 0 {
		if strings.Contains(out.Stderr, "No such file") {
			return nil, sandboxoperator.ErrNotFound
		}
		return nil, fmt.Errorf("list %s: %s", p, strings.TrimSpace(out.Stderr))
	}
	entries := []sandboxoperator.Entry{}
	for _, line := range strings.Split(strings.TrimSuffix(out.Stdout, "\x00"), "\x00") {
		f := strings.SplitN(line, "|", 5)
		if len(f) != 5 {
			continue
		}
		entries = append(entries, entry(workdir, f[4], f[0], f[1], f[2], f[3]))
	}
	return entries, nil
}
