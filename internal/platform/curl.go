package platform

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// curlProgram is the curl that is run: the one of the system, or the one
// the package names at link time, which has HTTP/2 for sure (flake.nix):
//
//	go build -ldflags "-X devtools/internal/platform.curlProgram=/nix/store/.../bin/curl"
var curlProgram = "curl"

// CurlRequest is one POST over HTTP/2.
type CurlRequest struct {
	URL     string      // https, unless the request is a test's
	Headers [][2]string // name and value
	Body    []byte
	Timeout time.Duration // of the whole request
	CA      string        // a file of certificates to trust instead of the system's; tests only
}

// maxCurlAnswer bounds what is read of the answer, in bytes. Apple's
// service answers with nothing or with one short JSON object.
const maxCurlAnswer = 16 << 10

// ErrCurlConfig is a request that cannot be written as a config of curl.
var ErrCurlConfig = errors.New("platform: a request that curl cannot be given")

// Curl sends r with program (curlProgram for "") and returns the status of
// the answer and its body, at most maxCurlAnswer bytes. Everything of the
// request, the token in its URL and the headers above all, goes in on
// curl's standard input as a config (curl --config -), so that no process
// list shows it, and -q comes first, so that a ~/.curlrc changes nothing.
// An answer of any status is no error; err says that none came.
func Curl(ctx context.Context, program string, r CurlRequest) (status int, body []byte, err error) {
	config, err := curlConfig(r)
	if err != nil {
		return 0, nil, err
	}
	if program == "" {
		program = curlProgram
	}
	ctx, cancel := context.WithTimeout(ctx, r.Timeout+5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, program, "-q", "--config", "-")
	cmd.Stdin = strings.NewReader(config)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &limitWriter{w: &stdout, n: maxCurlAnswer}
	cmd.Stderr = &limitWriter{w: &stderr, n: 4096}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = time.Second
	runErr := cmd.Run()
	// The last line is the status, which --write-out adds.
	out := stdout.Bytes()
	i := bytes.LastIndexByte(out, '\n')
	if i >= 0 {
		status, _ = strconv.Atoi(strings.TrimSpace(string(out[i+1:])))
		body = out[:i]
	}
	if runErr == nil && status >= 100 {
		return status, body, nil
	}
	if ctx.Err() != nil {
		return 0, nil, fmt.Errorf("curl: %w", ctx.Err())
	}
	if line, _, _ := strings.Cut(strings.TrimSpace(stderr.String()), "\n"); line != "" {
		return 0, nil, errors.New(line)
	}
	if runErr == nil {
		runErr = errors.New("no status")
	}
	return 0, nil, fmt.Errorf("curl: %w", runErr)
}

// curlConfig is r in the grammar of curl's config files: one option a line,
// its value in double quotes, in which a backslash escapes a quote, a
// backslash and the letters of the control characters. A NUL cannot be
// written, and a header with a line break would be two.
func curlConfig(r CurlRequest) (string, error) {
	if r.Timeout < time.Second || strings.ContainsAny(r.URL, "\x00\r\n") || bytes.IndexByte(r.Body, 0) >= 0 ||
		len(r.Body) > 0 && r.Body[0] == '@' { // data-binary would read a file
		return "", ErrCurlConfig
	}
	var b strings.Builder
	line := func(option, value string) {
		b.WriteString(option + " = \"" + curlQuote.Replace(value) + "\"\n")
	}
	line("url", r.URL)
	b.WriteString("http2\nsilent\nshow-error\n")
	line("request", "POST")
	line("proto", "=https")
	line("connect-timeout", "10")
	line("max-time", strconv.Itoa(int(r.Timeout/time.Second)))
	if r.CA != "" {
		line("cacert", r.CA)
	}
	for _, h := range r.Headers {
		if strings.ContainsAny(h[0]+h[1], "\x00\r\n") {
			return "", ErrCurlConfig
		}
		line("header", h[0]+": "+h[1])
	}
	line("data-binary", string(r.Body))
	line("write-out", "\n%{http_code}")
	return b.String(), nil
}

var curlQuote = strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\t", `\t`, "\n", `\n`, "\r", `\r`, "\v", `\v`)
