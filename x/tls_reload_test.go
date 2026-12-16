/*
 * SPDX-FileCopyrightText: © 2017-2026 Istari Digital, Inc.
 * SPDX-License-Identifier: Apache-2.0
 */

package x

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// testCA is a CA that signs leaf certificates for the tests.
type testCA struct {
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
	pem  []byte
}

func newTestCA(t *testing.T) *testCA {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "test CA"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	require.NoError(t, err)
	cert, err := x509.ParseCertificate(der)
	require.NoError(t, err)
	return &testCA{cert: cert, key: key, pem: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})}
}

// leaf writes a leaf certificate for localhost with the given serial to dir/tls.crt and
// dir/tls.key, as a certificate manager writes a renewed pair.
func (ca *testCA) leaf(t *testing.T, dir string, serial int64) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(serial),
		Subject:      pkix.Name{CommonName: "localhost"},
		DNSNames:     []string{"localhost"},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca.cert, &key.PublicKey, ca.key)
	require.NoError(t, err)
	kder, err := x509.MarshalECPrivateKey(key)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "tls.crt"),
		pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "tls.key"),
		pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: kder}), 0600))
}

func servedSerial(t *testing.T, r *keyPairReloader) int64 {
	c, err := r.current()
	require.NoError(t, err)
	leaf, err := x509.ParseCertificate(c.Certificate[0])
	require.NoError(t, err)
	return leaf.SerialNumber.Int64()
}

func TestKeyPairReloaderPicksUpRenewal(t *testing.T) {
	dir := t.TempDir()
	ca := newTestCA(t)
	ca.leaf(t, dir, 100)

	clock := time.Now()
	r, err := newKeyPairReloader(filepath.Join(dir, "tls.crt"), filepath.Join(dir, "tls.key"))
	require.NoError(t, err)
	r.now = func() time.Time { return clock }
	require.Equal(t, int64(100), servedSerial(t, r))

	// renewed: the files change, but are not looked at again before the interval
	ca.leaf(t, dir, 101)
	future := time.Now().Add(time.Minute)
	require.NoError(t, os.Chtimes(filepath.Join(dir, "tls.crt"), future, future))
	require.Equal(t, int64(100), servedSerial(t, r))

	clock = clock.Add(certReloadCheckEvery + time.Second)
	require.Equal(t, int64(101), servedSerial(t, r))
}

func TestKeyPairReloaderKeepsPairWhenRenewalIsHalfWritten(t *testing.T) {
	dir := t.TempDir()
	ca := newTestCA(t)
	ca.leaf(t, dir, 200)

	clock := time.Now()
	r, err := newKeyPairReloader(filepath.Join(dir, "tls.crt"), filepath.Join(dir, "tls.key"))
	require.NoError(t, err)
	r.now = func() time.Time { return clock }

	// only the certificate is replaced: it does not match the key yet
	other := t.TempDir()
	ca.leaf(t, other, 201)
	crt, err := os.ReadFile(filepath.Join(other, "tls.crt"))
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "tls.crt"), crt, 0600))
	future := time.Now().Add(time.Minute)
	require.NoError(t, os.Chtimes(filepath.Join(dir, "tls.crt"), future, future))

	clock = clock.Add(certReloadCheckEvery + time.Second)
	require.Equal(t, int64(200), servedSerial(t, r), "the pair in use is kept")

	// the key follows: the renewed pair is served
	key, err := os.ReadFile(filepath.Join(other, "tls.key"))
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "tls.key"), key, 0600))
	later := future.Add(time.Minute)
	require.NoError(t, os.Chtimes(filepath.Join(dir, "tls.key"), later, later))
	clock = clock.Add(certReloadCheckEvery + time.Second)
	require.Equal(t, int64(201), servedSerial(t, r))
}

func TestKeyPairReloaderRefusesUnreadablePairAtStart(t *testing.T) {
	dir := t.TempDir()
	_, err := newKeyPairReloader(filepath.Join(dir, "tls.crt"), filepath.Join(dir, "tls.key"))
	require.Error(t, err)
}

// A server made by GenerateServerTLSConfig hands a new connection the renewed certificate
// without a restart.
func TestServerTLSConfigServesRenewedCertificate(t *testing.T) {
	dir := t.TempDir()
	ca := newTestCA(t)
	ca.leaf(t, dir, 300)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "ca.crt"), ca.pem, 0600))

	cfg, err := GenerateServerTLSConfig(&TLSHelperConfig{
		CertRequired: true,
		Cert:         filepath.Join(dir, "tls.crt"),
		Key:          filepath.Join(dir, "tls.key"),
		RootCACert:   filepath.Join(dir, "ca.crt"),
		ClientAuth:   "VERIFYIFGIVEN",
	})
	require.NoError(t, err)
	require.Empty(t, cfg.Certificates)
	require.NotNil(t, cfg.GetCertificate)

	ln, err := tls.Listen("tcp", "127.0.0.1:0", cfg)
	require.NoError(t, err)
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			_ = c.(*tls.Conn).Handshake()
			_ = c.Close()
		}
	}()

	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(ca.pem)
	serial := func() int64 {
		c, err := tls.Dial("tcp", ln.Addr().String(), &tls.Config{RootCAs: pool, ServerName: "localhost"})
		require.NoError(t, err)
		defer c.Close()
		return c.ConnectionState().PeerCertificates[0].SerialNumber.Int64()
	}
	require.Equal(t, int64(300), serial())

	ca.leaf(t, dir, 301)
	future := time.Now().Add(time.Hour)
	require.NoError(t, os.Chtimes(filepath.Join(dir, "tls.crt"), future, future))
	require.NoError(t, os.Chtimes(filepath.Join(dir, "tls.key"), future, future))
	// the interval is a real 10 s here: wait it out rather than reach into the config
	time.Sleep(certReloadCheckEvery + 500*time.Millisecond)
	require.Equal(t, int64(301), serial())
}
