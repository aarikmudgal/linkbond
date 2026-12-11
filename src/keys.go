package main

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"time"
)

// Verify the relay's tunnel IP independently of its public dial address.
const relayIdentity = "10.203.47.1"

type identity struct {
	cert, key []byte
}

func newIdentity(role string, usage x509.ExtKeyUsage) (identity, error) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return identity{}, err
	}
	now := time.Now()
	template := &x509.Certificate{
		Subject:     pkix.Name{CommonName: role},
		NotBefore:   now.Add(-24 * time.Hour),
		NotAfter:    now.AddDate(5, 0, 0),
		KeyUsage:    x509.KeyUsageDigitalSignature,
		ExtKeyUsage: []x509.ExtKeyUsage{usage},
	}
	if usage == x509.ExtKeyUsageServerAuth {
		template.IPAddresses = []net.IP{net.ParseIP(relayIdentity)}
	}
	cert, err := x509.CreateCertificate(rand.Reader, template, template, pub, priv)
	if err != nil {
		return identity{}, err
	}
	key, err := x509.MarshalPKCS8PrivateKey(priv)
	return identity{cert: cert, key: key}, err
}

func generateKeys(dir string) error {
	client, err := newIdentity("client", x509.ExtKeyUsageClientAuth)
	if err != nil {
		return err
	}
	relay, err := newIdentity("relay", x509.ExtKeyUsageServerAuth)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	clientPath := filepath.Join(dir, "client.key")
	if err := writeKey(clientPath, client, relay.cert); err != nil {
		return err
	}
	if err := writeKey(filepath.Join(dir, "relay.key"), relay, client.cert); err != nil {
		return errors.Join(err, os.Remove(clientPath))
	}
	return nil
}

func checkKeyMode(f *os.File) error {
	stat, err := f.Stat()
	if err != nil {
		return err
	}
	if !stat.Mode().IsRegular() || stat.Mode().Perm()&0077 != 0 {
		return fmt.Errorf("%s must be a private regular file (chmod 600)", f.Name())
	}
	return nil
}

func writeKey(path string, own identity, peerCert []byte) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	if err = checkKeyMode(f); err == nil {
		bundle := pem.EncodeToMemory(&pem.Block{Type: "PEER CERTIFICATE", Bytes: peerCert})
		bundle = append(bundle, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: own.cert})...)
		bundle = append(bundle, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: own.key})...)
		_, err = f.Write(bundle)
	}
	if err = errors.Join(err, f.Close()); err != nil {
		return errors.Join(err, os.Remove(path))
	}
	return nil
}

func loadTLS(path string, server bool) (*tls.Config, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if err := checkKeyMode(f); err != nil {
		return nil, err
	}
	bundle, err := io.ReadAll(io.LimitReader(f, 16<<10))
	if err != nil {
		return nil, err
	}
	block, own := pem.Decode(bundle)
	if block == nil || block.Type != "PEER CERTIFICATE" {
		return nil, fmt.Errorf("%s is missing its peer certificate", path)
	}
	peer, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return nil, err
	}
	if server && peer.Subject.CommonName != "client" || !server && peer.Subject.CommonName != "relay" {
		return nil, fmt.Errorf("%s has the wrong role for this endpoint", path)
	}
	cert, err := tls.X509KeyPair(own, own)
	if err != nil {
		return nil, err
	}
	pins := x509.NewCertPool()
	pins.AddCert(peer)
	conf := &tls.Config{
		MinVersion:   tls.VersionTLS13,
		Certificates: []tls.Certificate{cert},
		VerifyConnection: func(cs tls.ConnectionState) error {
			if !cs.PeerCertificates[0].Equal(peer) {
				return errors.New("peer certificate mismatch")
			}
			return nil
		},
	}
	if server {
		conf.ClientCAs = pins
		conf.ClientAuth = tls.RequireAndVerifyClientCert
	} else {
		conf.RootCAs = pins
		conf.ServerName = relayIdentity
	}
	return conf, nil
}
