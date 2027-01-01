package platform

import (
	"context"
	"encoding/pem"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A fake curl that keeps its arguments and its standard input: the token
// and the body are in the one and never in the other, and -q comes first.
func TestCurlGetsEverythingSecretOnItsStandardInput(t *testing.T) {
	dir := t.TempDir()
	curl := filepath.Join(dir, "curl")
	script := "#!/bin/sh\nprintf '%s\\n' \"$@\" > " + dir + "/args\ncat > " + dir + "/stdin\nprintf '{\"reason\":\"BadDeviceToken\"}\\n400'\n"
	if err := os.WriteFile(curl, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	status, body, err := Curl(context.Background(), curl, CurlRequest{
		URL: "https://api.example/3/device/c0ffee", Headers: [][2]string{{"authorization", "bearer s3cret"}},
		Body: []byte(`{"a":"\u00e9 \"x\" \\"}`), Timeout: 5 * time.Second,
	})
	if err != nil || status != 400 || string(body) != `{"reason":"BadDeviceToken"}` {
		t.Fatalf("Curl = %d %q %v", status, body, err)
	}
	args, _ := os.ReadFile(filepath.Join(dir, "args"))
	if string(args) != "-q\n--config\n-\n" {
		t.Errorf("curl ran with %q", args)
	}
	in, _ := os.ReadFile(filepath.Join(dir, "stdin"))
	for _, want := range []string{"url = \"https://api.example/3/device/c0ffee\"\n", "header = \"authorization: bearer s3cret\"\n", "http2\n", `data-binary = "{\"a\":\"\\u00e9 \\\"x\\\" \\\\\"}"` + "\n"} {
		if !strings.Contains(string(in), want) {
			t.Errorf("the config lacks %q:\n%s", want, in)
		}
	}
}

func TestCurlWithoutAnAnswerIsAnErrorInItsWords(t *testing.T) {
	curl := filepath.Join(t.TempDir(), "curl")
	os.WriteFile(curl, []byte("#!/bin/sh\ncat >/dev/null\nprintf '\\n000'\necho 'curl: (6) Could not resolve host: api.example' >&2\nexit 6\n"), 0o755)
	status, _, err := Curl(context.Background(), curl, CurlRequest{URL: "https://api.example/", Timeout: 5 * time.Second})
	if status != 0 || err == nil || err.Error() != "curl: (6) Could not resolve host: api.example" {
		t.Fatalf("Curl = %d, %v", status, err)
	}
}

func TestCurlRefusesWhatItsConfigCannotSay(t *testing.T) {
	for name, r := range map[string]CurlRequest{
		"a header of two lines": {URL: "https://a/", Headers: [][2]string{{"x", "a\nurl = b"}}, Timeout: time.Second},
		"a url of two lines":    {URL: "https://a/\n", Timeout: time.Second},
		"a body that is a file": {URL: "https://a/", Body: []byte("@/etc/passwd"), Timeout: time.Second},
		"a body with a NUL":     {URL: "https://a/", Body: []byte{0}, Timeout: time.Second},
		"no time":               {URL: "https://a/"},
	} {
		if _, _, err := Curl(context.Background(), "/nonexistent", r); !errors.Is(err, ErrCurlConfig) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// The real curl against a server of this process: what curlConfig quotes
// arrives as it was, over HTTP/2.
func TestTheRealCurlSendsTheRequestAsItIs(t *testing.T) {
	if _, err := exec.LookPath("curl"); err != nil {
		t.Skip("no curl here")
	}
	body := "{\"a\":\"tab\\t \\\"quoted\\\" back\\\\slash é %{http_code}\",\n\t\"b\":1}"
	var got, auth, proto, path string
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		got, auth, proto, path = string(b), r.Header.Get("authorization"), r.Proto, r.URL.Path
		w.WriteHeader(410)
		io.WriteString(w, `{"reason":"Unregistered"}`)
	}))
	srv.EnableHTTP2 = true
	srv.StartTLS()
	defer srv.Close()
	ca := filepath.Join(t.TempDir(), "ca.pem")
	os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw}), 0o600)
	status, answer, err := Curl(context.Background(), "", CurlRequest{
		URL: srv.URL + "/3/device/ab", Headers: [][2]string{{"authorization", `bearer a"b\c`}},
		Body: []byte(body), Timeout: 10 * time.Second, CA: ca,
	})
	if err != nil {
		t.Fatal(err)
	}
	if status != 410 || string(answer) != `{"reason":"Unregistered"}` {
		t.Errorf("the answer is %d %q", status, answer)
	}
	if got != body || auth != `bearer a"b\c` || proto != "HTTP/2.0" || path != "/3/device/ab" {
		t.Errorf("the server got %q, %q, %s, %s", got, auth, proto, path)
	}
}

func TestLockWaitWaitsForTheHolder(t *testing.T) {
	path := filepath.Join(t.TempDir(), "lock")
	held, err := Lock(path)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	if _, err := LockWait(ctx, path); !errors.Is(err, ErrLocked) {
		t.Fatalf("LockWait of a held lock = %v", err)
	}
	time.AfterFunc(20*time.Millisecond, func() { held.Close() })
	f, err := LockWait(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	f.Close()
}
