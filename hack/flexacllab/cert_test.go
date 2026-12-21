package main

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"net"
	"testing"

	certificates "k8s.io/api/certificates/v1"
)

func TestServingRequest(t *testing.T) {
	t.Parallel()
	const node = "local-test"
	const user = "system:node:" + node
	for _, tc := range []struct {
		name   string
		change func(*x509.CertificateRequest, *certificates.CertificateSigningRequestSpec)
	}{
		{"lab worker", nil},
		{"another requester", func(_ *x509.CertificateRequest, s *certificates.CertificateSigningRequestSpec) {
			s.Username = "system:node:other"
		}},
		{"other common name", func(r *x509.CertificateRequest, _ *certificates.CertificateSigningRequestSpec) {
			r.Subject.CommonName = "system:node:other"
		}},
		{"extra DNS name", func(r *x509.CertificateRequest, _ *certificates.CertificateSigningRequestSpec) {
			r.DNSNames = append(r.DNSNames, "another-worker")
		}},
		{"control plane IP", func(r *x509.CertificateRequest, _ *certificates.CertificateSigningRequestSpec) {
			r.IPAddresses = []net.IP{net.ParseIP(apiIP)}
		}},
		{"client usage", func(_ *x509.CertificateRequest, s *certificates.CertificateSigningRequestSpec) {
			s.Usages = append(s.Usages, certificates.UsageClientAuth)
		}},
		{"wrong signer", func(_ *x509.CertificateRequest, s *certificates.CertificateSigningRequestSpec) {
			s.SignerName = certificates.KubeAPIServerClientSignerName
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, key, err := ed25519.GenerateKey(rand.Reader)
			if err != nil {
				t.Fatal(err)
			}
			r := x509.CertificateRequest{Subject: pkix.Name{CommonName: user, Organization: []string{"system:nodes"}}, DNSNames: []string{node}, IPAddresses: []net.IP{net.ParseIP(workerIP)}}
			s := certificates.CertificateSigningRequestSpec{Username: user, SignerName: certificates.KubeletServingSignerName, Usages: []certificates.KeyUsage{certificates.UsageDigitalSignature, certificates.UsageServerAuth}}
			if tc.change != nil {
				tc.change(&r, &s)
			}
			der, err := x509.CreateCertificateRequest(rand.Reader, &r, key)
			if err != nil {
				t.Fatal(err)
			}
			s.Request = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Bytes: der})
			if validServingRequest(s, node) != (tc.change == nil) {
				t.Fatal("unexpected CSR acceptance")
			}
		})
	}
}
