package main

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"net"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"testing/synctest"

	certificates "k8s.io/api/certificates/v1"
)

func TestWaitKubeletServing(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name                 string
		delayed, unreachable bool
	}{
		{"already serving", false, false}, {"CSR appears after Node Ready", true, false}, {"kubelet never reachable", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			l := newTestLab(t)
			node := l.node("local")
			_, key, err := ed25519.GenerateKey(rand.Reader)
			if err != nil {
				t.Fatal(err)
			}
			user := "system:node:" + node
			der, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{Subject: pkix.Name{CommonName: user, Organization: []string{"system:nodes"}}, DNSNames: []string{node}, IPAddresses: []net.IP{net.ParseIP(workerIP)}}, key)
			if err != nil {
				t.Fatal(err)
			}
			csr := certificates.CertificateSigningRequest{}
			csr.Name = "serving"
			csr.Spec = certificates.CertificateSigningRequestSpec{Username: user, SignerName: certificates.KubeletServingSignerName, Usages: []certificates.KeyUsage{certificates.UsageServerAuth}, Request: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Bytes: der})}
			approved, probed := false, false
			l.execute = func(c *exec.Cmd) ([]byte, error) {
				switch {
				case slices.Contains(c.Args, "csr"):
					if tc.delayed && probed && !approved {
						return json.Marshal(certificates.CertificateSigningRequestList{Items: []certificates.CertificateSigningRequest{csr}})
					}
					return []byte(`{"items":[]}`), nil
				case slices.Contains(c.Args, "approve") && slices.Contains(c.Args, "serving"):
					approved = true
					return nil, nil
				case strings.Contains(strings.Join(c.Args, " "), "/nodes/"+node+"/proxy/healthz"):
					probed = true
					if tc.unreachable || (tc.delayed && !approved) {
						return nil, errors.New("TLS not ready")
					}
					return []byte("ok"), nil
				default:
					return nil, errors.New("unexpected command")
				}
			}
			synctest.Test(t, func(t *testing.T) {
				l.ctx = t.Context()
				if err := l.waitKubeletServing(); (err != nil) != tc.unreachable || !probed || approved != tc.delayed {
					t.Fatalf("probed=%t approved=%t err=%v", probed, approved, err)
				}
			})
		})
	}
}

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
			if validServingRequest(s, node, workerIP) != (tc.change == nil) {
				t.Fatal("unexpected CSR acceptance")
			}
		})
	}
}
