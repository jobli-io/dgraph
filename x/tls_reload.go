/*
 * SPDX-FileCopyrightText: © 2017-2026 Istari Digital, Inc.
 * SPDX-License-Identifier: Apache-2.0
 */

package x

import (
	"crypto/tls"
	"os"
	"sync"
	"time"

	"github.com/golang/glog"
	"github.com/pkg/errors"
)

// certReloadCheckEvery is how often, at most, the certificate files are looked at again.
// A handshake in between uses the pair already loaded.
const certReloadCheckEvery = 10 * time.Second

// keyPairReloader serves a certificate and key pair from files that are replaced while the
// process runs, as a certificate manager renews them (a Kubernetes Secret volume swaps the
// files in place). The pair is read again when either file's modification time or size has
// changed; a pair that does not load (one file written, the other not yet) is skipped and
// the previous pair kept, so a renewal never breaks the handshakes in progress.
type keyPairReloader struct {
	certFile, keyFile string

	mu        sync.Mutex
	cert      *tls.Certificate
	certStamp fileStamp
	keyStamp  fileStamp
	checked   time.Time
	now       func() time.Time
}

type fileStamp struct {
	mod  time.Time
	size int64
}

func stampOf(path string) (fileStamp, error) {
	fi, err := os.Stat(path)
	if err != nil {
		return fileStamp{}, err
	}
	return fileStamp{mod: fi.ModTime(), size: fi.Size()}, nil
}

// newKeyPairReloader loads the pair once, and fails as tls.LoadX509KeyPair does if it
// cannot: a process does not start with a certificate it cannot read.
func newKeyPairReloader(certFile, keyFile string) (*keyPairReloader, error) {
	r := &keyPairReloader{certFile: certFile, keyFile: keyFile, now: time.Now}
	if err := r.load(); err != nil {
		return nil, err
	}
	return r, nil
}

func (r *keyPairReloader) load() error {
	cs, err := stampOf(r.certFile)
	if err != nil {
		return err
	}
	ks, err := stampOf(r.keyFile)
	if err != nil {
		return err
	}
	cert, err := tls.LoadX509KeyPair(r.certFile, r.keyFile)
	if err != nil {
		return err
	}
	r.cert, r.certStamp, r.keyStamp, r.checked = &cert, cs, ks, r.now()
	return nil
}

// current returns the pair to present, reading the files again if they have changed.
func (r *keyPairReloader) current() (*tls.Certificate, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.now().Sub(r.checked) < certReloadCheckEvery {
		return r.cert, nil
	}
	r.checked = r.now()
	cs, cerr := stampOf(r.certFile)
	ks, kerr := stampOf(r.keyFile)
	if cerr != nil || kerr != nil || (cs == r.certStamp && ks == r.keyStamp) {
		return r.cert, nil
	}
	prev := r.cert
	if err := r.load(); err != nil {
		glog.Warningf("TLS: %s and %s changed but do not load (%v); keeping the pair in use",
			r.certFile, r.keyFile, err)
		r.cert = prev
		return prev, nil
	}
	glog.Infof("TLS: loaded the renewed certificate %s", r.certFile)
	return r.cert, nil
}

func (r *keyPairReloader) getCertificate(*tls.ClientHelloInfo) (*tls.Certificate, error) {
	return r.current()
}

func (r *keyPairReloader) getClientCertificate(*tls.CertificateRequestInfo) (
	*tls.Certificate, error) {
	return r.current()
}

// reloadingServerCert sets tlsCfg to present the pair in certFile and keyFile, read again
// when the files are renewed.
func reloadingServerCert(tlsCfg *tls.Config, certFile, keyFile string) error {
	r, err := newKeyPairReloader(certFile, keyFile)
	if err != nil {
		return errors.Wrapf(err, "while loading the certificate %s", certFile)
	}
	tlsCfg.GetCertificate = r.getCertificate
	return nil
}

// reloadingClientCert sets tlsCfg to present the pair in certFile and keyFile as a client,
// read again when the files are renewed.
func reloadingClientCert(tlsCfg *tls.Config, certFile, keyFile string) error {
	r, err := newKeyPairReloader(certFile, keyFile)
	if err != nil {
		return errors.Wrapf(err, "while loading the certificate %s", certFile)
	}
	tlsCfg.GetClientCertificate = r.getClientCertificate
	return nil
}
