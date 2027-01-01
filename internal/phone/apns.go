package phone

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"devtools/internal/phone/phonewire"
	"devtools/internal/platform"
)

// Apple's push service: the key of the config, the token made with it, and
// the request (docs/mobile-protocol.md, section 9).

// errNoKey: the config names no key.
var errNoKey = errors.New("the config of the machine names no key for Apple's service (phone-push)")

// apnsKey is the key of the phone-push line.
type apnsKey struct {
	id, team string
	key      *ecdsa.PrivateKey
}

// maxKeyFile bounds a .p8 file, which has about 250 bytes.
const maxKeyFile = 16 << 10

// pushKey reads the key the config names: errNoKey without the line.
func (o *Options) pushKey() (*apnsKey, error) {
	if o.Push == nil {
		return nil, errNoKey
	}
	line, err := o.Push()
	if err != nil {
		return nil, err
	}
	if line == nil {
		return nil, errNoKey
	}
	path := line.KeyPath
	if rest, ok := strings.CutPrefix(path, "~/"); ok {
		home, err := os.UserHomeDir()
		if err != nil {
			return nil, err
		}
		path = filepath.Join(home, rest)
	}
	if !filepath.IsAbs(path) {
		return nil, fmt.Errorf("phone-push names %s, which is not absolute", line.KeyPath)
	}
	b, ok, err := readBounded(path, maxKeyFile)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, fmt.Errorf("phone-push names %s, which does not exist", line.KeyPath)
	}
	block, _ := pem.Decode(b)
	if block == nil {
		return nil, fmt.Errorf("%s is no .p8 file of Apple's", line.KeyPath)
	}
	any, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	key, isEC := any.(*ecdsa.PrivateKey)
	if err != nil || !isEC || key.Curve != elliptic.P256() {
		return nil, fmt.Errorf("%s holds no P-256 key, as a .p8 file of Apple's does", line.KeyPath)
	}
	return &apnsKey{line.KeyID, line.TeamID, key}, nil
}

// jwt is the provider token of the key, made at now: ES256 over the header
// and the claims, r and s as 32 bytes each.
func (k *apnsKey) jwt(now time.Time) (string, error) {
	enc := base64.RawURLEncoding
	part := func(v any) string { b, _ := json.Marshal(v); return enc.EncodeToString(b) }
	text := part(struct {
		Alg string `json:"alg"`
		Kid string `json:"kid"`
	}{"ES256", k.id}) + "." + part(struct {
		Iss string `json:"iss"`
		Iat int64  `json:"iat"`
	}{k.team, now.Unix()})
	h := sha256.Sum256([]byte(text))
	r, s, err := ecdsa.Sign(rand.Reader, k.key, h[:])
	if err != nil {
		return "", err
	}
	var sig [64]byte
	r.FillBytes(sig[:32])
	s.FillBytes(sig[32:])
	return text + "." + enc.EncodeToString(sig[:]), nil
}

// providerToken is the cached token of k, made again when it is TokenLife
// old, from another key, or refused, a token Apple called expired. The
// cache is shared under the lock, because Apple takes a new one only every
// 20 minutes.
func (o *Options) providerToken(k *apnsKey, refused string) (token string, err error) {
	err = o.Dir.locked(func() error {
		var t phonewire.ProviderToken
		if err := o.Dir.readJSON(phonewire.TokenFile, &t); err != nil {
			t = phonewire.ProviderToken{} // a cache: a new token replaces it
		}
		now := time.Now()
		age := now.Sub(time.Unix(t.Made, 0))
		if t.Token != "" && t.Token != refused && t.KeyID == k.id && t.TeamID == k.team && age >= 0 && age < phonewire.TokenLife && k.made(t.Token) {
			token = t.Token
			return nil
		}
		if token, err = k.jwt(now); err != nil {
			return err
		}
		return o.Dir.writeJSON(phonewire.TokenFile, phonewire.ProviderToken{KeyID: k.id, TeamID: k.team, Token: token, Made: now.Unix()})
	})
	return token, err
}

// made reports whether the token is signed with k: the file of the key may
// have been replaced under the same id.
func (k *apnsKey) made(token string) bool {
	i := strings.LastIndexByte(token, '.')
	if i < 0 {
		return false
	}
	sig, err := base64.RawURLEncoding.DecodeString(token[i+1:])
	if err != nil || len(sig) != 64 {
		return false
	}
	h := sha256.Sum256([]byte(token[:i]))
	return ecdsa.Verify(&k.key.PublicKey, h[:], bigInt(sig[:32]), bigInt(sig[32:]))
}

// apnsTimeout bounds one request.
const apnsTimeout = 15 * time.Second

// sender is the Sender that runs curl with the token of k. It calls check
// right before every request, the second one after a new token too, and
// makes none once that fails.
func (o *Options) sender(k *apnsKey, check func(p Push) error) Sender {
	if o.Sender != nil {
		return func(ctx context.Context, p Push) (int, string, error) {
			if err := check(p); err != nil {
				return 0, "", err
			}
			return o.Sender(ctx, p)
		}
	}
	return func(ctx context.Context, p Push) (status int, reason string, err error) {
		refused := ""
		for {
			token, err := o.providerToken(k, refused)
			if err != nil {
				return 0, "", err
			}
			if err := check(p); err != nil {
				return 0, "", err
			}
			status, reason, err = o.post(ctx, token, p)
			if status == 403 && reason == "ExpiredProviderToken" && refused == "" {
				refused = token // the clock was wrong when it was made, say
				continue
			}
			return status, reason, err
		}
	}
}

// post is one request to Apple's service.
func (o *Options) post(ctx context.Context, token string, p Push) (status int, reason string, err error) {
	host, kind, topic := phonewire.HostProduction, phonewire.TypeAlert, p.Target.Topic
	if p.Target.Environment == phonewire.EnvDevelopment {
		host = phonewire.HostDevelopment
	}
	if p.Activity {
		kind, topic = phonewire.TypeLiveActivity, topic+phonewire.LiveActivityTopic
	}
	status, body, err := platform.Curl(ctx, o.Curl, platform.CurlRequest{
		URL: "https://" + host + "/3/device/" + p.Target.Token,
		Headers: [][2]string{
			{"authorization", "bearer " + token}, {"apns-id", p.ID}, {"apns-topic", topic}, {"apns-push-type", kind},
			{"apns-priority", strconv.Itoa(p.Priority)}, {"apns-expiration", strconv.FormatInt(p.Expires, 10)}, {"content-type", "application/json"},
		},
		Body: p.Body, Timeout: apnsTimeout,
	})
	if err != nil {
		return 0, "", err
	}
	var answer struct {
		Reason string `json:"reason"`
	}
	json.Unmarshal(body, &answer) // a 200 has no body
	return status, oneLine(answer.Reason, 100), nil
}
