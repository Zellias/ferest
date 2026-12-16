package main

// Every device has its own key. Its id is the fingerprint of that key, and all
// traffic between devices is TLS 1.3 with both sides proving they hold theirs.

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/binary"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net"
	"net/http"
	"os"
	"time"
)

const protocol = 2 // devices speaking the old, unencrypted protocol cannot connect

func newIdentity() (tls.Certificate, []byte, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return tls.Certificate{}, nil, err
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "ferest"},
		NotBefore: time.Unix(0, 0), NotAfter: time.Date(2200, 1, 1, 0, 0, 0, 0, time.UTC),
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return tls.Certificate{}, nil, err
	}
	priv, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return tls.Certificate{}, nil, err
	}
	saved := append(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: priv})...)
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}, saved, nil
}

// loadIdentity keeps the same key between runs, so trusted devices stay recognised.
func loadIdentity(file string) (tls.Certificate, error) {
	if data, err := os.ReadFile(file); err == nil {
		if c, err := tls.X509KeyPair(data, data); err == nil {
			return c, nil
		}
	}
	c, data, err := newIdentity()
	if err != nil {
		return c, err
	}
	return c, os.WriteFile(file, data, 0o600)
}

func fingerprint(der []byte) string {
	c, err := x509.ParseCertificate(der)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(c.RawSubjectPublicKeyInfo)
	return hex.EncodeToString(sum[:16])
}

func (a *App) setIdentity(c tls.Certificate) {
	a.cert, a.id = c, fingerprint(c.Certificate[0])
}

func (a *App) serverTLS() *tls.Config {
	return &tls.Config{Certificates: []tls.Certificate{a.cert}, ClientAuth: tls.RequestClientCert, MinVersion: tls.VersionTLS13}
}

// senderID is the proven identity of whoever sent the request, or "".
func senderID(r *http.Request) string {
	if r.TLS == nil || len(r.TLS.PeerCertificates) == 0 {
		return ""
	}
	return fingerprint(r.TLS.PeerCertificates[0].Raw)
}

// newClient talks to other devices. With an id it refuses anyone but that device.
func (a *App) newClient(id string) *http.Client {
	cfg := &tls.Config{
		Certificates: []tls.Certificate{a.cert}, MinVersion: tls.VersionTLS13,
		InsecureSkipVerify: true, // there is no certificate authority; the key itself is checked below
		VerifyConnection: func(s tls.ConnectionState) error {
			if len(s.PeerCertificates) == 0 || (id != "" && fingerprint(s.PeerCertificates[0].Raw) != id) {
				return errors.New("this is not the expected device")
			}
			return nil
		},
	}
	// No overall timeout: large files take long. No proxy: traffic stays on the LAN.
	return &http.Client{Transport: &http.Transport{
		DialContext:         (&net.Dialer{Timeout: 5 * time.Second}).DialContext,
		TLSClientConfig:     cfg,
		TLSHandshakeTimeout: 5 * time.Second,
		IdleConnTimeout:     30 * time.Second,
	}}
}

// client returns the (reused) client pinned to one device.
func (a *App) client(id string) *http.Client {
	a.mu.Lock()
	defer a.mu.Unlock()
	c := a.clients[id]
	if c == nil {
		c = a.newClient(id)
		a.clients[id] = c
	}
	return c
}

func commitment(nonce []byte, id string) string {
	sum := sha256.Sum256(append(append([]byte("ferest-commit"), nonce...), id...))
	return hex.EncodeToString(sum[:])
}

// pairingCode is shown on both screens. The asking side commits to its random
// number before seeing the other one, so someone in the middle cannot search for
// keys that happen to produce equal codes.
func pairingCode(asker, answerer string, askerNonce, answererNonce []byte) string {
	h := sha256.New()
	for _, p := range [][]byte{[]byte("ferest-code"), []byte(asker), []byte(answerer), askerNonce, answererNonce} {
		binary.Write(h, binary.BigEndian, uint32(len(p)))
		h.Write(p)
	}
	return fmt.Sprintf("%04d", binary.BigEndian.Uint32(h.Sum(nil))%10000)
}
