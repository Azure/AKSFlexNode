package main

import (
	"context"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/tidwall/gjson"
	certificates "k8s.io/api/certificates/v1"
)

const (
	apiIP    = "192.168.118.2"
	workerIP = "192.168.118.10"
	proxy    = "/api/v1/namespaces/kube-system/services/http:aks-flex-controller:80/proxy"
	pool     = "aksflexnodes"
	zeroID   = "00000000-0000-0000-0000-000000000000"
)

func (l *lab) sudo(args ...string) (string, error) {
	return l.cmd(append([]string{"sudo", "-n"}, args...)...)
}
func (l *lab) kind(args ...string) error {
	path, err := exec.LookPath("kind")
	if err != nil {
		return err
	}
	_, err = l.sudo(append([]string{"env", "KIND_EXPERIMENTAL_PROVIDER=podman", "KUBECONFIG=" + l.kubeconfig(), path}, args...)...)
	return err
}

func (l *lab) kindExists() (bool, error) {
	ids, err := l.sudo("podman", "ps", "-aq", "--no-trunc", "--filter", "label=io.x-k8s.kind.cluster="+l.name())
	if err != nil {
		return false, err
	}
	if ids == "" {
		return false, nil
	}
	// kind may have been interrupted after creating the container but before
	// returning its ID. Only adopt it if it has this run's private marker.
	if l.KindID == "" && regexp.MustCompile(`^[a-f0-9]{64}$`).MatchString(ids) {
		marker, err := l.sudo("podman", "inspect", "-f", `{{range .Mounts}}{{if eq .Destination "/run/flexacllab-owner"}}{{.Source}}{{end}}{{end}}`, ids)
		if err != nil {
			return false, err
		}
		if marker == l.file("kind-owner") {
			l.KindID = ids
			if err := l.save(); err != nil {
				return false, err
			}
		}
	}
	if ids != l.KindID {
		return false, errors.New("kind container ID differs from saved owner; refusing to manage it")
	}
	return true, nil
}

func (l *lab) kindUp() error {
	exists, err := l.kindExists()
	if err != nil {
		return err
	}
	if !exists {
		if l.KindID != "" {
			return errors.New("kind cluster disappeared; run down before recreating")
		}
		config := l.file("kind.yaml")
		if err = os.WriteFile(l.file("kind-owner"), []byte(l.Owner), 0600); err != nil {
			return err
		}
		if err = os.WriteFile(config, []byte(`kind: Cluster
apiVersion: kind.x-k8s.io/v1alpha4
nodes:
- role: control-plane
  extraMounts:
  - hostPath: `+strconv.Quote(l.file("kind-owner"))+`
    containerPath: /run/flexacllab-owner
    readOnly: true
kubeadmConfigPatches:
- |
  kind: ClusterConfiguration
  apiServer:
    certSANs: ["localhost", "127.0.0.1", "`+apiIP+`"]
`), 0600); err != nil {
			return err
		}
		if err = l.kind("create", "cluster", "--retain", "--config", config, "--name", l.name(), "--kubeconfig", l.kubeconfig(), "--wait", "180s"); err != nil {
			return err
		}
		l.KindID, err = l.sudo("podman", "inspect", "-f", "{{.Id}}", l.name()+"-control-plane")
		if err != nil {
			return err
		}
		if err = l.save(); err != nil {
			return err
		}
	}
	info, err := os.Lstat(l.kubeconfig())
	if exists && errors.Is(err, os.ErrNotExist) {
		if err = l.kind("export", "kubeconfig", "--name", l.name(), "--kubeconfig", l.kubeconfig()); err != nil {
			return fmt.Errorf("recover interrupted kind create (inspect control plane or run down): %w", err)
		}
		info, err = os.Lstat(l.kubeconfig())
	}
	if err != nil || !info.Mode().IsRegular() {
		return errors.New("kind did not finish writing a kubeconfig; inspect the control plane or run down")
	}
	if stat, ok := info.Sys().(*syscall.Stat_t); ok && stat.Uid == 0 {
		if _, err = l.sudo("chown", "--no-dereference", strconv.Itoa(os.Getuid()), l.kubeconfig()); err != nil {
			return err
		}
	}
	if err = os.Chmod(l.kubeconfig(), 0600); err != nil {
		return err
	}
	if err = l.linkKind(); err != nil {
		return err
	}
	if _, err = l.kubectl("get", "--raw", proxy+"/healthz"); err == nil {
		return nil
	}
	return l.controller()
}

func (l *lab) tap() string {
	if l.peer {
		return "u" + l.Owner[:12]
	}
	return "t" + l.Owner[:12]
}
func (l *lab) workerIP() string {
	if l.peer {
		return "192.168.118.11"
	}
	return workerIP
}

func (l *lab) links() []string {
	names := []string{l.veth(), "t" + l.Owner[:12]}
	if l.Workers == 2 {
		names = append(names, l.worker("peer").tap())
	}
	return append(names, l.bridge())
}
func (l *lab) bridge() string { return "b" + l.Owner[:12] }
func (l *lab) veth() string   { return "v" + l.Owner[:12] }
func (l *lab) checkLink(name string) (bool, error) {
	data, err := os.ReadFile("/sys/class/net/" + name + "/ifalias") // #nosec G304 -- generated interface name from validated owner ID
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if strings.TrimSpace(string(data)) != l.Owner {
		return false, fmt.Errorf("interface %s is not owned by this lab", name)
	}
	return true, nil
}
func (l *lab) firewall(action string) error {
	_, err := l.sudo("iptables", "-w", action, "FORWARD", "-i", l.bridge(), "-o", l.bridge(), "-m", "comment", "--comment", l.Owner, "-j", "ACCEPT")
	return err
}

// An interrupted up can leave the peer on the host. Move it only if it is
// still paired with our owned veth, never just because its name matches.
func (l *lab) attachPeer(pid, peer string) error {
	data, err := l.sudo("ip", "-j", "-d", "link", "show", "dev", l.veth())
	if err != nil {
		return err
	}
	host := gjson.Get(data, "0")
	if host.Get("linkinfo.info_kind").String() != "veth" || host.Get("ifalias").String() != l.Owner {
		return errors.New("expected a lab-owned veth")
	}
	if !host.Get("link_netnsid").Exists() {
		if host.Get("link").String() != peer {
			return fmt.Errorf("interface %s has an unexpected peer", l.veth())
		}
		if _, err = l.sudo("ip", "link", "set", peer, "netns", pid); err != nil {
			return err
		}
	}
	data, err = l.sudo("nsenter", "-t", pid, "-n", "ip", "-j", "-d", "link", "show", "dev", peer)
	if err != nil {
		return fmt.Errorf("locate kind veth peer: %w", err)
	}
	guest := gjson.Get(data, "0")
	if guest.Get("linkinfo.info_kind").String() != "veth" || guest.Get("link_index").Int() == 0 || guest.Get("link_index").Int() != host.Get("ifindex").Int() {
		return fmt.Errorf("interface %s is not the peer of %s", peer, l.veth())
	}
	return nil
}

// Only the kubelet and kind need this link. Internet traffic uses QEMU's
// user NIC, so there is no host NAT, DNS server, or forwarding sysctl.
func (l *lab) linkKind() error {
	pid, err := l.sudo("podman", "inspect", "-f", "{{.State.Pid}}", l.KindID)
	if err != nil {
		return err
	}
	if n, err := strconv.Atoi(pid); err != nil || n <= 1 {
		return errors.New("kind control plane stopped; start the saved Podman container")
	}
	peer := "p" + l.Owner[:12]
	links := l.links()
	slices.Reverse(links)
	for _, name := range links {
		found, err := l.checkLink(name)
		if err != nil {
			return err
		}
		var cmds []string
		if !found {
			create := "tuntap add dev " + name + " mode tap user " + strconv.Itoa(os.Getuid())
			switch name {
			case l.bridge():
				create = "link add " + name + " type bridge"
			case l.veth():
				create = "link add " + name + " type veth peer name " + peer
			}
			cmds = append(cmds, create, "link set "+name+" alias "+l.Owner)
		}
		if name != l.bridge() {
			cmds = append(cmds, "link set "+name+" master "+l.bridge())
		}
		cmds = append(cmds, "link set "+name+" up")
		for _, cmd := range cmds {
			if _, err = l.sudo(strings.Fields("ip " + cmd)...); err != nil {
				return err
			}
		}
	}
	if err = l.attachPeer(pid, peer); err != nil {
		return err
	}
	if l.firewall("-C") != nil {
		if err = l.firewall("-I"); err != nil {
			return err
		}
	}
	for _, cmd := range []string{"addr replace " + apiIP + "/24 dev " + peer, "link set " + peer + " up"} {
		if _, err = l.sudo(strings.Fields("nsenter -t " + pid + " -n ip " + cmd)...); err != nil {
			return err
		}
	}
	node := l.name() + "-control-plane"
	ip, err := l.kubectl("get", "node", node, "-o", `jsonpath={.status.addresses[?(@.type=='InternalIP')].address}`)
	if err != nil {
		return err
	}
	if ip != apiIP {
		if _, err = l.sudo("podman", "exec", l.KindID, "sed", "-i", `s/--node-ip=[^ "]*/--node-ip=`+apiIP+`/`, "/var/lib/kubelet/kubeadm-flags.env"); err != nil {
			return err
		}
		if _, err = l.sudo("podman", "exec", l.KindID, "systemctl", "restart", "kubelet"); err != nil {
			return err
		}
		if _, err = l.kubectl("wait", "--for=jsonpath={.status.addresses[?(@.type=='InternalIP')].address}="+apiIP, "node/"+node, "--timeout=120s"); err != nil {
			return err
		}
	}
	endpoint := apiIP + ":6443"
	if _, err = l.kubectl("-n", "kube-system", "set", "env", "ds/kindnet", "CONTROL_PLANE_ENDPOINT="+endpoint); err != nil {
		return err
	}
	cfg, err := l.kubectl("-n", "kube-system", "get", "cm/kube-proxy", "-o", `jsonpath={.data.kubeconfig\.conf}`)
	if err != nil {
		return err
	}
	updated := regexp.MustCompile(`server: https://\S+`).ReplaceAllString(cfg, "server: https://"+endpoint)
	if cfg != updated {
		patch, _ := json.Marshal(map[string]any{"data": map[string]string{"kubeconfig.conf": updated + "\n"}})
		if _, err = l.kubeInput(string(patch), "-n", "kube-system", "patch", "cm/kube-proxy", "--type=merge", "--patch-file=/dev/stdin"); err != nil {
			return err
		}
		_, err = l.kubectl("-n", "kube-system", "rollout", "restart", "ds/kube-proxy")
	}
	return err
}

func (l *lab) kindDown() error {
	exists, err := l.kindExists()
	if err != nil {
		return err
	}
	if exists {
		if err = l.kind("delete", "cluster", "--name", l.name(), "--kubeconfig", l.kubeconfig()); err != nil {
			return err
		}
	}
	if l.firewall("-C") == nil {
		if err = l.firewall("-D"); err != nil {
			return err
		}
	}
	for _, name := range l.links() {
		found, err := l.checkLink(name)
		if err != nil {
			return err
		}
		if found {
			if _, err = l.sudo("ip", "link", "delete", name); err != nil {
				return err
			}
		}
	}
	return nil
}

func (l *lab) controller() error {
	image := "localhost/" + l.name() + ":controller"
	if err := l.buildImage(l.source, "aks-flex-controller", image); err != nil {
		return err
	}
	archive := l.file("controller.tar")
	if _, err := l.cmd("podman", "save", "-o", archive, image); err != nil {
		return err
	}
	if err := l.kind("load", "image-archive", archive, "--name", l.name()); err != nil {
		return err
	}
	module, err := l.invoke(nil, l.source, "go", "mod", "download", "-json", "github.com/Azure/unbounded")
	if err != nil {
		return err
	}
	mod := gjson.GetBytes(module, "Dir").String()
	if mod == "" {
		return errors.New("cannot find Unbounded CRDs in the module cache")
	}
	for _, kind := range []string{"machineoperations", "machineoperationcredentials"} {
		if _, err = l.kubectl("apply", "-f", mod+"/deploy/machina/crd/unbounded-cloud.io_"+kind+".yaml"); err != nil {
			return err
		}
	}
	for i, role := range []string{"system:node-bootstrapper", "system:certificates.k8s.io:certificatesigningrequests:nodeclient"} {
		binding, err := l.kubectl("create", "clusterrolebinding", fmt.Sprintf("flex-bootstrap-%d", i), "--clusterrole="+role, "--group=system:bootstrappers:aks-flex-node", "--dry-run=client", "-ojson")
		if err != nil {
			return err
		}
		if _, err = l.apply(binding); err != nil {
			return err
		}
	}
	manifest, err := l.kubectl("kustomize", filepath.Join(l.source, "hack/controller-deployment"))
	if err != nil {
		return err
	}
	manifest = strings.ReplaceAll(manifest, "--enable-csr-approver=false", "--enable-csr-approver=true")
	manifest = regexp.MustCompile(`(?m)^(\s*(?:- )?image: ).*$`).ReplaceAllString(manifest, "${1}"+image)
	manifest = regexp.MustCompile(`imagePullPolicy: \w+`).ReplaceAllString(manifest, "imagePullPolicy: Never")
	if _, err = l.apply(manifest); err != nil {
		return err
	}
	if _, err = l.kubectl("-n", "kube-system", "rollout", "status", "deployment/aks-flex-controller", "--timeout=180s"); err != nil {
		return err
	}
	return l.wait(time.Minute, func() error { _, err := l.kubectl("get", "--raw", proxy+"/healthz"); return err })
}

func (l *lab) apply(doc string) (string, error) { return l.kubeInput(doc, "apply", "-f", "-") }

// A worker can be Ready before its serving CSR exists. Check the actual TLS
// path used by kubectl logs, including when a previous certificate is valid.
func (l *lab) waitKubeletServing() error {
	probe := *l
	ctx, cancel := context.WithTimeout(l.ctx, 2*time.Minute)
	defer cancel()
	probe.ctx = ctx
	for {
		if err := probe.approveServingCertificate(); err != nil {
			return err
		}
		out, err := probe.kubectl("get", "--raw", "/api/v1/nodes/"+l.node("local")+"/proxy/healthz", "--request-timeout=5s")
		if err == nil && out == "ok" {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("waiting for kubelet serving TLS on %s: %w", l.node("local"), ctx.Err())
		case <-time.After(2 * time.Second):
		}
	}
}

func (l *lab) approveServingCertificate() error {
	name := l.node("local")
	raw, err := l.kubectl("get", "csr", "--field-selector=spec.signerName="+certificates.KubeletServingSignerName, "-ojson")
	if err != nil {
		return err
	}
	var list certificates.CertificateSigningRequestList
	if err = json.Unmarshal([]byte(raw), &list); err != nil {
		return errors.New("invalid certificate request list")
	}
	for _, item := range list.Items {
		if len(item.Status.Conditions) != 0 || item.Spec.Username != "system:node:"+name {
			continue
		}
		if !validServingRequest(item.Spec, name, l.workerIP()) {
			return fmt.Errorf("unexpected serving identity on CSR %s; inspect before approval", item.Name)
		}
		if _, err = l.kubectl("certificate", "approve", item.Name); err != nil {
			return err
		}
	}
	return nil
}

func validServingRequest(spec certificates.CertificateSigningRequestSpec, node, ip string) bool {
	if spec.SignerName != certificates.KubeletServingSignerName || spec.Username != "system:node:"+node || !slices.Contains(spec.Usages, certificates.UsageServerAuth) {
		return false
	}
	for _, usage := range spec.Usages {
		switch usage {
		case certificates.UsageServerAuth, certificates.UsageDigitalSignature, certificates.UsageKeyEncipherment:
		default:
			return false
		}
	}
	block, rest := pem.Decode(spec.Request)
	if block == nil || len(rest) != 0 || block.Type != "CERTIFICATE REQUEST" {
		return false
	}
	req, err := x509.ParseCertificateRequest(block.Bytes)
	return err == nil && req.CheckSignature() == nil && req.Subject.CommonName == spec.Username &&
		slices.Equal(req.Subject.Organization, []string{"system:nodes"}) && slices.Equal(req.DNSNames, []string{node}) &&
		len(req.IPAddresses) == 1 && req.IPAddresses[0].String() == ip && len(req.URIs) == 0 && len(req.EmailAddresses) == 0
}

func (l *lab) localConfig() (string, error) {
	v, err := l.kubectl("version", "-ojson")
	if err != nil {
		return "", err
	}
	version, _, _ := strings.Cut(strings.TrimPrefix(gjson.Get(v, "serverVersion.gitVersion").String(), "v"), "+")
	ca, err := l.kubectl("config", "view", "--minify", "--raw", "-o", "jsonpath={.clusters[0].cluster.certificate-authority-data}")
	if err != nil {
		return "", err
	}
	dns, err := l.kubectl("-n", "kube-system", "get", "svc/kube-dns", "-o", "jsonpath={.spec.clusterIP}")
	if err != nil {
		return "", err
	}
	name := l.node("local")
	id := l.localClusterID()
	if err = l.setMachine(version, "1"); err != nil {
		return "", err
	}
	token, err := l.sudo("podman", "exec", l.KindID, "kubeadm", "token", "create", "--ttl=24h", "--groups=system:bootstrappers:aks-flex-node")
	if err != nil {
		return "", err
	}
	return fmt.Sprintf(`{
  "azure": {
    "subscriptionId": %q, "tenantId": %q, "resourceManagerEndpoint": "https://management.azure.com",
    "targetAgentPoolName": %q, "bootstrapToken": {"token": %q}, "arc": {"enabled": false},
    "targetCluster": {"resourceId": %q, "location": "local"}
  },
  "agent": {
    "logLevel": "info", "logDir": "/var/log/aks-flex-node", "nodeName": %q,
    "machineClient": {"mode": "in-cluster", "endpointUrl": %q}, "requireMachineRegistration": true
  },
  "components": {"kubernetes": %q}, "networking": {"dnsServiceIP": %q},
  "node": {"kubelet": {"clusterFQDN": "%s:6443", "caCertData": %q, "nodeIP": %q}}
}`, zeroID, zeroID, pool, token, id, name, proxy, version, dns, apiIP, ca, l.workerIP()), nil
}

func (l *lab) localClusterID() string {
	return "/subscriptions/" + zeroID + "/resourceGroups/local/providers/Microsoft.ContainerService/managedClusters/" + l.name()
}

// A null ConfigMap entry removes the goal, as AKS does before a deletion signal.
func (l *lab) setMachine(version, settings string) error {
	name := l.node("local")
	var entry any
	if version != "" {
		entry = fmt.Sprintf(`{
  "name": %q, "id": %q, "type": "Microsoft.ContainerService/managedClusters/agentPools/machines",
  "properties": {
    "eTag": %q, "provisioningState": "Succeeded",
    "kubernetes": {"orchestratorVersion": %q, "nodeLabels": {}, "nodeTaints": []}
  }
}`, name, l.localClusterID()+"/agentPools/"+pool+"/machines/"+name, settings, version)
	}
	patch, err := json.Marshal(map[string]any{"data": map[string]any{name + ".json": entry}})
	if err != nil {
		return err
	}
	_, err = l.kubectl("-n", "kube-system", "patch", "cm/aks-flex-machines", "--type=merge", "-p", string(patch))
	return err
}
