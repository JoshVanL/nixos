package main

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"math/big"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/spf13/cobra"
)

// Notifications reach the phone as Web Push: the ws pages, added to the
// phone's home screen, subscribe with the phone's push service (Apple's),
// and ws hands that service each notification, encrypted with a key only
// the phone holds. The service relays it without being able to read it, and
// a tap on it opens the pages themselves. The message encryption is RFC
// 8291, and what proves to the push service that the sender is the one the
// phone subscribed to is VAPID, RFC 8292.

var b64 = base64.RawURLEncoding

// pushSub is a browser's subscription, as its pushManager gives it.
type pushSub struct {
	Endpoint string `json:"endpoint"`
	Keys     struct {
		P256dh string `json:"p256dh"` // the browser's public key
		Auth   string `json:"auth"`   // a secret shared with it
	} `json:"keys"`
}

// pushKeys is this machine's VAPID key and the subscriptions, kept beside
// the state file and readable by the user only.
type pushKeys struct {
	Private string    `json:"private"` // the VAPID key's secret number
	Subs    []pushSub `json:"subscriptions,omitempty"`
}

func pushPath(statePath string) string { return filepath.Join(filepath.Dir(statePath), "push.json") }

// pushLocked runs change with the file locked against the other process
// that uses it (ws serve takes subscriptions, ws watch drops dead ones),
// and saves what change leaves when it reports having changed something.
func pushLocked(statePath string, change func(k *pushKeys, priv *ecdsa.PrivateKey) (bool, error)) error {
	path := pushPath(statePath)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	lock, err := os.OpenFile(path+".lock", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		return err
	}
	k, priv, made, err := readPush(path)
	if err != nil {
		return err
	}
	changed, err := change(&k, priv)
	if err != nil || !(changed || made) {
		return err
	}
	b, _ := json.MarshalIndent(k, "", "  ")
	tmp, err := os.CreateTemp(filepath.Dir(path), ".push-*.json")
	if err != nil {
		return err
	}
	_, err = tmp.Write(b)
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Chmod(tmp.Name(), 0o600)
	}
	if err != nil {
		os.Remove(tmp.Name())
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// readPush reads the key and subscriptions. A key is made only when there
// is no file yet: a file that cannot be read or understood is an error,
// never a reason for a new key, which would cut every phone off for good.
func readPush(path string) (k pushKeys, priv *ecdsa.PrivateKey, made bool, err error) {
	b, err := os.ReadFile(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		priv, err = ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			return k, nil, false, err
		}
		k.Private = b64.EncodeToString(priv.D.FillBytes(make([]byte, 32)))
		return k, priv, true, nil
	case err != nil:
		return k, nil, false, err
	}
	if err := json.Unmarshal(b, &k); err != nil {
		return k, nil, false, fmt.Errorf("%s: %w", path, err)
	}
	d, err := b64.DecodeString(k.Private)
	if err != nil || len(d) != 32 {
		return k, nil, false, fmt.Errorf("%s holds no usable key", path)
	}
	priv = &ecdsa.PrivateKey{D: new(big.Int).SetBytes(d)}
	priv.Curve = elliptic.P256()
	priv.X, priv.Y = priv.Curve.ScalarBaseMult(d)
	return k, priv, false, nil
}

// loadPush is the key and subscriptions as they stand, the key made the
// first time.
func loadPush(statePath string) (pushKeys, *ecdsa.PrivateKey, error) {
	var k pushKeys
	var priv *ecdsa.PrivateKey
	err := pushLocked(statePath, func(got *pushKeys, p *ecdsa.PrivateKey) (bool, error) {
		k, priv = *got, p
		return false, nil
	})
	return k, priv, err
}

// vapidPublic is the key a browser subscribes with: the point, uncompressed.
func vapidPublic(priv *ecdsa.PrivateKey) string {
	pub, err := priv.PublicKey.ECDH()
	if err != nil {
		return ""
	}
	return b64.EncodeToString(pub.Bytes())
}

// subscribe remembers a browser's subscription, and reports whether it was
// new: a browser hands its own in again each time it opens the pages.
func subscribe(statePath string, s pushSub) (added bool, err error) {
	u, err := url.Parse(s.Endpoint)
	if err != nil || u.Scheme != "https" || s.Keys.P256dh == "" || s.Keys.Auth == "" {
		return false, fmt.Errorf("not a push subscription")
	}
	err = pushLocked(statePath, func(k *pushKeys, _ *ecdsa.PrivateKey) (bool, error) {
		if slices.ContainsFunc(k.Subs, func(o pushSub) bool { return o.Endpoint == s.Endpoint }) {
			return false, nil
		}
		k.Subs, added = append(k.Subs, s), true
		return true, nil
	})
	return added, err
}

// encryptPush is a message for one subscription as the body of a push
// request (RFC 8291, aes128gcm). The sender's one-time key and the salt are
// given, so that it can be checked against the RFC's example.
func encryptPush(plain []byte, s pushSub, sender *ecdh.PrivateKey, salt []byte) ([]byte, error) {
	uaRaw, err := b64.DecodeString(strings.TrimRight(s.Keys.P256dh, "="))
	if err != nil {
		return nil, err
	}
	auth, err := b64.DecodeString(strings.TrimRight(s.Keys.Auth, "="))
	if err != nil {
		return nil, err
	}
	ua, err := ecdh.P256().NewPublicKey(uaRaw)
	if err != nil {
		return nil, err
	}
	shared, err := sender.ECDH(ua)
	if err != nil {
		return nil, err
	}
	asPub := sender.PublicKey().Bytes()
	info := append(append([]byte("WebPush: info\x00"), uaRaw...), asPub...)
	ikm, err := hkdf.Key(sha256.New, shared, auth, string(info), 32)
	if err != nil {
		return nil, err
	}
	cek, err := hkdf.Key(sha256.New, ikm, salt, "Content-Encoding: aes128gcm\x00", 16)
	if err != nil {
		return nil, err
	}
	nonce, err := hkdf.Key(sha256.New, ikm, salt, "Content-Encoding: nonce\x00", 12)
	if err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(cek)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	// One record: the message, then the mark of the last record.
	sealed := gcm.Seal(nil, nonce, append(slices.Clone(plain), 2), nil)
	var out bytes.Buffer
	out.Write(salt)
	_ = binary.Write(&out, binary.BigEndian, uint32(4096))
	out.WriteByte(byte(len(asPub)))
	out.Write(asPub)
	out.Write(sealed)
	return out.Bytes(), nil
}

// vapidHeader is the Authorization header that tells a push service who
// sends: a token signed with the key the phone subscribed with.
func vapidHeader(priv *ecdsa.PrivateKey, endpoint, subject string, now time.Time) (string, error) {
	u, err := url.Parse(endpoint)
	if err != nil {
		return "", err
	}
	enc := func(v any) string { b, _ := json.Marshal(v); return b64.EncodeToString(b) }
	unsigned := enc(map[string]string{"typ": "JWT", "alg": "ES256"}) + "." +
		enc(map[string]any{"aud": u.Scheme + "://" + u.Host, "exp": now.Add(12 * time.Hour).Unix(), "sub": subject})
	sum := sha256.Sum256([]byte(unsigned))
	r, s, err := ecdsa.Sign(rand.Reader, priv, sum[:])
	if err != nil {
		return "", err
	}
	sig := append(r.FillBytes(make([]byte, 32)), s.FillBytes(make([]byte, 32))...)
	return "vapid t=" + unsigned + "." + b64.EncodeToString(sig) + ", k=" + vapidPublic(priv), nil
}

// pushNote is what the page's service worker shows.
type pushNote struct {
	Title string `json:"title"`
	Body  string `json:"body"`
	URL   string `json:"url"` // the page a tap opens
}

// pushAll sends a notification to every subscribed browser, and forgets
// the ones the push service says are gone. It returns how many took it.
func pushAll(statePath, subject, urgency string, n pushNote) (int, error) {
	k, priv, err := loadPush(statePath)
	if err != nil {
		return 0, err
	}
	return pushTo(statePath, priv, k.Subs, subject, urgency, n)
}

// pushTo sends a notification to these subscriptions. The file is not held
// while the sends are on their way; the dead ones are taken out of it as
// it then stands, so one handed in meanwhile is kept.
func pushTo(statePath string, priv *ecdsa.PrivateKey, subs []pushSub, subject, urgency string, n pushNote) (int, error) {
	plain, _ := json.Marshal(n)
	sent := 0
	var dead []string
	var lastErr error
	for _, s := range subs {
		status, err := pushOne(priv, s, subject, urgency, plain)
		switch {
		case err != nil:
			lastErr = err
		case status == http.StatusNotFound || status == http.StatusGone:
			dead = append(dead, s.Endpoint)
		case status/100 != 2:
			lastErr = fmt.Errorf("the push service answered %d", status)
		default:
			sent++
		}
	}
	if len(dead) > 0 {
		_ = pushLocked(statePath, func(k *pushKeys, _ *ecdsa.PrivateKey) (bool, error) {
			k.Subs = slices.DeleteFunc(k.Subs, func(o pushSub) bool { return slices.Contains(dead, o.Endpoint) })
			return true, nil
		})
	}
	return sent, lastErr
}

func pushOne(priv *ecdsa.PrivateKey, s pushSub, subject, urgency string, plain []byte) (int, error) {
	sender, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		return 0, err
	}
	salt := make([]byte, 16)
	if _, err := rand.Read(salt); err != nil {
		return 0, err
	}
	body, err := encryptPush(plain, s, sender, salt)
	if err != nil {
		return 0, err
	}
	auth, err := vapidHeader(priv, s.Endpoint, subject, time.Now())
	if err != nil {
		return 0, err
	}
	req, err := http.NewRequest("POST", s.Endpoint, bytes.NewReader(body))
	if err != nil {
		return 0, err
	}
	req.Header.Set("Content-Encoding", "aes128gcm")
	req.Header.Set("Content-Type", "application/octet-stream")
	req.Header.Set("TTL", "3600")
	req.Header.Set("Urgency", map[string]string{"critical": "high", "low": "low"}[urgency])
	if req.Header.Get("Urgency") == "" {
		req.Header.Set("Urgency", "normal")
	}
	req.Header.Set("Authorization", auth)
	resp, err := (&http.Client{Timeout: 10 * time.Second}).Do(req)
	if err != nil {
		return 0, err
	}
	resp.Body.Close()
	return resp.StatusCode, nil
}

// withFlag gives a command a yes-or-no flag.
func withFlag(name, usage string, c *cobra.Command) *cobra.Command {
	c.Flags().Bool(name, false, usage)
	return c
}

// pushWorker is the script the pages register to receive notifications
// while they are closed: it shows each one, and a tap opens its page.
const pushWorker = `self.addEventListener('push', function (e) {
  var d = {};
  try { d = e.data.json(); } catch (_) {}
  e.waitUntil(self.registration.showNotification(d.title || 'ws', {body: d.body || '', data: {url: d.url || '/'}}));
});
// A tap opens the app, but not reliably at the page asked for: a phone may
// start it at its first page whatever address it is given. So the address
// is left where the page looks for it when it opens or comes to the front,
// and a page already open is told as well.
self.addEventListener('notificationclick', function (e) {
  e.notification.close();
  var u = e.notification.data.url;
  e.waitUntil(caches.open('ws-nav').then(function (c) {
    return c.put('/pending', new Response(u));
  }).then(function () {
    return clients.matchAll({type: 'window', includeUncontrolled: true});
  }).then(function (cs) {
    if (cs.length) {
      cs.forEach(function (c) { c.postMessage({url: u}); });
      return cs[0].focus ? cs[0].focus() : null;
    }
    return clients.openWindow(u);
  }));
});
`
