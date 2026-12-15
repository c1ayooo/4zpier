package deploy

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"golang.org/x/crypto/ssh"
)

// clientConn is one authenticated SSH connection. Every command runs in its
// own session on it; the Deployer opens one connection per operation.
type clientConn struct {
	*ssh.Client
	fingerprint string
	trust       Trust
}

// outcome is what the host answered to one command. code is the exit status,
// or -1 when the command ended without one (a signal, a lost connection).
type outcome struct {
	out  string
	code int
}

// RemoteError is a command the host ran that did not do what was asked. The
// tail of its output is included: it is the only account of what went wrong.
type RemoteError struct {
	Err    error
	Output string
}

func (e *RemoteError) Error() string {
	msg := e.Err.Error()
	if tail := tailOf(e.Output, 600); tail != "" {
		msg += "：" + tail
	}
	return msg
}

func (e *RemoteError) Unwrap() error { return e.Err }

// outputLimit caps what one command's output keeps in memory.
const outputLimit = 1 << 20

func tailOf(s string, n int) string {
	s = strings.TrimSpace(s)
	if len(s) > n {
		return "…" + s[len(s)-n:]
	}
	return s
}

// must runs cmd and returns its output, turning a non-zero exit into an error.
func (c *clientConn) must(ctx context.Context, cmd string, stdin io.Reader) (string, error) {
	res, err := c.exec(ctx, cmd, stdin)
	if err != nil {
		return res.out, err
	}
	if res.code != 0 {
		return res.out, &RemoteError{Err: fmt.Errorf("远端命令失败（退出码 %d）", res.code), Output: res.out}
	}
	return res.out, nil
}

// exec runs cmd with stdin as its input. The error is for a command that could
// not be run to completion (transport, cancellation); its exit status is in
// the outcome for the caller to judge.
func (c *clientConn) exec(ctx context.Context, cmd string, stdin io.Reader) (outcome, error) {
	sess, err := c.NewSession()
	if err != nil {
		return outcome{code: -1}, fmt.Errorf("开会话：%w", err)
	}
	defer sess.Close()
	// stdout and stderr are read by separate goroutines; one bounded buffer
	// each, so a chatty command cannot grow the control plane's memory.
	stdout, stderr := &limitedBuffer{max: outputLimit}, &limitedBuffer{max: outputLimit}
	sess.Stdout, sess.Stderr = stdout, stderr
	if stdin != nil {
		sess.Stdin = stdin
	}
	done := make(chan error, 1)
	go func() { done <- sess.Run(cmd) }()
	var runErr error
	select {
	case runErr = <-done:
	case <-ctx.Done():
		// Closing the session ends the remote command's input and output; the
		// exit status is then unknown rather than zero.
		_ = sess.Close()
		<-done
		return outcome{out: stdout.String() + stderr.String(), code: -1}, ctx.Err()
	}
	out := stdout.String()
	if s := stderr.String(); s != "" {
		if out != "" && !strings.HasSuffix(out, "\n") {
			out += "\n"
		}
		out += s
	}
	res := outcome{out: out, code: -1}
	var exitErr *ssh.ExitError
	if errors.As(runErr, &exitErr) {
		res.code = exitErr.ExitStatus()
		return res, nil
	}
	if runErr != nil {
		return res, runErr
	}
	res.code = 0
	return res, nil
}

// limitedBuffer keeps the last max bytes of what is written to it.
type limitedBuffer struct {
	buf bytes.Buffer
	max int
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	if b.max <= 0 {
		return len(p), nil
	}
	if b.buf.Len()+len(p) > b.max {
		over := b.buf.Len() + len(p) - b.max
		if over > b.buf.Len() {
			over = b.buf.Len()
		}
		b.buf.Next(over)
		if len(p) > b.max {
			p = p[len(p)-b.max:]
		}
	}
	return b.buf.Write(p)
}

func (b *limitedBuffer) String() string { return b.buf.String() }

// quote makes s one shell word: single quotes, with the closing of the quote
// around each embedded single quote.
func quote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// remoteHashes returns the sha256 of each relative path under dir that exists
// on the host. A missing file has no entry.
func (c *clientConn) remoteHashes(ctx context.Context, dir string, rels []string) (map[string]string, error) {
	if len(rels) == 0 {
		return map[string]string{}, nil
	}
	quoted := make([]string, len(rels))
	for i, r := range rels {
		quoted[i] = quote(r)
	}
	res, err := c.exec(ctx, "cd -- "+quote(dir)+" 2>/dev/null && sha256sum -- "+strings.Join(quoted, " ")+" 2>/dev/null", nil)
	if err != nil {
		return nil, err
	}
	// A directory that does not exist yet, or sha256sum finding no file, exits
	// non-zero; both simply mean nothing is there.
	if res.code != 0 && res.out == "" {
		return map[string]string{}, nil
	}
	hashes := map[string]string{}
	for _, line := range strings.Split(res.out, "\n") {
		line = strings.TrimRight(line, "\r")
		if len(line) < 65 || line[64] != ' ' {
			continue
		}
		sum := line[:64]
		if _, err := hex.DecodeString(sum); err != nil {
			continue
		}
		hashes[strings.TrimSpace(line[65:])] = sum
	}
	return hashes, nil
}

// put streams content to the absolute path file through a temporary file,
// moves it into place with the given mode and returns the sha256 of what the
// host says it stored. The caller compares it with what was sent.
func (c *clientConn) put(ctx context.Context, file, mode string, content io.Reader) (string, error) {
	tmp := file + ".4zpier-tmp"
	out, err := c.must(ctx,
		"umask 077; cat > "+quote(tmp)+" && chmod "+mode+" -- "+quote(tmp)+" && mv -f -- "+quote(tmp)+" "+quote(file)+" && sha256sum -- "+quote(file),
		content)
	if err != nil {
		return "", err
	}
	if len(out) < 64 {
		return "", fmt.Errorf("主机没有回报 %s 的摘要", file)
	}
	return strings.TrimSpace(out[:64]), nil
}

// fileDigest is the sha256 of a local file, read in a stream.
func fileDigest(path string) (string, int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", 0, err
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(h, f)
	if err != nil {
		return "", 0, err
	}
	return hex.EncodeToString(h.Sum(nil)), n, nil
}

func textDigest(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}
