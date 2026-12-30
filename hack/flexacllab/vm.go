package main

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
)

func firmware() (string, string, error) {
	for _, dir := range []string{"/usr/share/edk2/ovmf/", "/usr/share/OVMF/", "/usr/share/edk2/x64/"} {
		for _, suffix := range []string{".fd", "_4M.fd"} {
			code, vars := dir+"OVMF_CODE"+suffix, dir+"OVMF_VARS"+suffix
			if _, err := os.Stat(code); err == nil {
				if _, err = os.Stat(vars); err == nil {
					return code, vars, nil
				}
			}
		}
	}
	return "", "", errors.New("install OVMF firmware (edk2-ovmf or ovmf)")
}

// Render the production units but defer starting them until SSH is available,
// the pool role is granted and bootstrap inputs can be delivered privately.
func (l *lab) ignition(target string) ([]byte, error) {
	dir := l.file("butane")
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	template := "aks-flex-node-agent-container.bu"
	inputs := map[string][]byte{"bootstrap.env": {}, "agent-container.env": {}}
	if l.Mode == "native" {
		template = "aks-flex-node-bootstrap.bu"
		script, err := os.ReadFile(filepath.Join(l.source, "scripts/bootstrap.sh"))
		if err != nil {
			return nil, err
		}
		inputs["bootstrap.sh"] = script
		inputs["base-config.json"] = []byte("{}")
	}
	for name, content := range inputs {
		if err := os.WriteFile(dir+"/"+name, content, 0600); err != nil {
			return nil, err
		}
	}
	bu, err := os.ReadFile(filepath.Join(l.source, "scripts", template))
	if err != nil {
		return nil, err
	}
	data, err := l.input(string(bu), "podman", "run", "--rm", "-i", "-v", dir+":/files:ro,Z", "quay.io/coreos/butane:v0.29.0", "--strict", "--files-dir", "/files")
	if err != nil {
		return nil, err
	}
	key, err := os.ReadFile(l.file("ssh/key.pub"))
	if err != nil {
		return nil, err
	}
	var doc map[string]any
	if err = json.Unmarshal([]byte(data), &doc); err != nil {
		return nil, errors.New("invalid Butane output")
	}
	system, _ := doc["systemd"].(map[string]any)
	units, _ := system["units"].([]any)
	storage, _ := doc["storage"].(map[string]any)
	files, _ := storage["files"].([]any)
	found := false
	for _, entry := range units {
		unit, _ := entry.(map[string]any)
		if unit["name"] == "aks-flex-node-bootstrap.service" {
			unit["enabled"] = false
			found = true
		}
	}
	if !found || storage == nil {
		return nil, errors.New("missing bootstrap unit or storage in Butane output")
	}
	doc["passwd"] = map[string]any{"users": []any{map[string]any{"name": "core", "shell": "/bin/bash", "groups": []string{"sudo", "systemd-journal"}, "sshAuthorizedKeys": []string{strings.TrimSpace(string(key))}}}}
	add := func(path, value string) {
		files = append(files, map[string]any{"path": path, "mode": 0644, "overwrite": true, "contents": map[string]string{"source": "data:;base64," + base64.StdEncoding.EncodeToString([]byte(value))}})
	}
	add("/etc/hostname", l.node(target)+"\n")
	if target == "local" {
		system["units"] = append(units, map[string]any{"name": "waagent.service", "mask": true})
		add("/etc/systemd/network/10-flex-user.network", "[Match]\nMACAddress=52:54:00:12:34:56\n[Network]\nDHCP=ipv4\n")
		if l.Environment == "local" {
			add("/etc/systemd/network/10-flex-cluster.network", "[Match]\nMACAddress="+l.clusterMAC()+"\n[Network]\nAddress="+l.workerIP()+"/24\n")
		}
	}
	storage["files"] = files
	return json.Marshal(doc)
}

func (l *lab) vmUUID() string {
	s := l.Owner
	if l.peer {
		if s[0] == '0' {
			s = "1" + s[1:]
		} else {
			s = "0" + s[1:]
		}
	}
	return strings.Join([]string{s[:8], s[8:12], s[12:16], s[16:20], s[20:]}, "-")
}

func (l *lab) clusterMAC() string {
	if l.peer {
		return "52:54:00:12:34:58"
	}
	return "52:54:00:12:34:57"
}
func (l *lab) vmFile(name string) string {
	if l.peer {
		name = "peer-" + name
	}
	return l.file(name)
}
func (l *lab) sshPort() *int {
	if l.peer {
		return &l.PeerPort
	}
	return &l.Port
}
func (l *lab) vmPID() (int, error) {
	raw, err := os.ReadFile(l.vmFile("qemu.pid"))
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil || pid <= 1 {
		return 0, errors.New("invalid QEMU PID")
	}
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", pid))
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	argv := strings.Split(string(data), "\x00")
	if !strings.HasSuffix(argv[0], "qemu-system-x86_64") || !slices.Contains(argv, l.vmFile("qemu.pid")) || !slices.Contains(argv, l.vmUUID()) {
		return 0, errors.New("PID does not belong to this VM; check qemu.pid")
	}
	return pid, nil
}

func (l *lab) startVM() error {
	if pid, err := l.vmPID(); err != nil || pid != 0 {
		return err
	}
	code, vars, err := firmware()
	if err != nil {
		return err
	}
	disk := l.vmFile("disk.qcow2")
	if _, err = os.Stat(disk); errors.Is(err, os.ErrNotExist) {
		if _, err := os.Stat(l.vmFile("booted")); err == nil {
			return errors.New("VM disk disappeared after first boot; run down before recreating")
		}
		if _, err = l.cmd("qemu-img", "create", "-f", "qcow2", "-F", "qcow2", "-b", l.Image, disk); err != nil {
			return err
		}
	}
	if _, err = os.Stat(l.vmFile("booted")); errors.Is(err, os.ErrNotExist) {
		info, err := l.cmd("qemu-img", "info", "--output=json", disk)
		if err != nil {
			return err
		}
		var size struct {
			Bytes int64 `json:"virtual-size"`
		}
		if err = json.Unmarshal([]byte(info), &size); err != nil {
			return err
		}
		if size.Bytes < 20<<30 {
			if _, err = l.cmd("qemu-img", "resize", disk, "20G"); err != nil {
				return err
			}
		}
	}
	nvram := l.vmFile("vars.fd")
	if _, err = os.Stat(nvram); errors.Is(err, os.ErrNotExist) {
		data, err := os.ReadFile(vars) // #nosec G304 -- fixed OVMF search paths
		if err != nil {
			return err
		}
		if err = os.WriteFile(nvram, data, 0600); err != nil { // #nosec G703 -- fixed filename under the private state directory
			return err
		}
	}
	// The old forwarding port may now belong to another process.
	port := l.sshPort()
	listener, err := net.Listen("tcp4", "127.0.0.1:"+strconv.Itoa(*port))
	if errors.Is(err, syscall.EADDRINUSE) {
		listener, err = net.Listen("tcp4", "127.0.0.1:0")
	}
	if err != nil {
		return fmt.Errorf("allocate local SSH port: %w", err)
	}
	addr, ok := listener.Addr().(*net.TCPAddr)
	_ = listener.Close()
	if !ok {
		return errors.New("cannot allocate local SSH port")
	}
	if *port != addr.Port {
		*port = addr.Port
		if err = l.save(); err != nil {
			return err
		}
	}
	name := l.name()
	if l.peer {
		name = l.node("local")
	}
	serial := l.path("logs/" + name + "-serial.log")
	args := []string{"qemu-system-x86_64", "-name", name, "-uuid", l.vmUUID(), "-machine", "q35", "-accel", "kvm", "-cpu", "host", "-m", "4096", "-smp", "4",
		"-drive", "if=pflash,unit=0,format=raw,readonly=on,file=" + code, "-drive", "if=pflash,unit=1,format=raw,file=" + nvram,
		"-drive", "if=virtio,format=qcow2,file=" + disk, "-display", "none", "-daemonize", "-pidfile", l.vmFile("qemu.pid"),
		"-chardev", "file,id=serial0,append=on,path=" + serial, "-serial", "chardev:serial0"}
	if err = os.MkdirAll(l.path("logs"), 0700); err != nil {
		return err
	}
	log, err := os.OpenFile(filepath.Clean(serial), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	if err = log.Close(); err != nil {
		return err
	}
	subnet := "10.0.2.0/24"
	host := "10.0.2.2"
	if l.Environment == "hybrid" {
		subnet = "192.168.111.0/24"
		host = "192.168.111.2"
	}
	args = append(args, "-nic", fmt.Sprintf("user,model=virtio-net-pci,mac=52:54:00:12:34:56,net=%s,hostfwd=tcp:127.0.0.1:%d-:22", subnet, *port))
	if l.Environment == "local" {
		args = append(args, "-nic", "tap,model=virtio-net-pci,mac="+l.clusterMAC()+",ifname="+l.tap()+",script=no,downscript=no")
	}
	if _, err = os.Stat(l.vmFile("booted")); errors.Is(err, os.ErrNotExist) {
		data, err := l.ignition("local")
		if err != nil {
			return err
		}
		// Gallery KVM builds can still select the Azure Ignition platform.
		// systemd-stub accepts an OEM string, avoiding any modification of the UKI.
		listener, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			return err
		}
		_, port, err := net.SplitHostPort(listener.Addr().String())
		if err != nil {
			return err
		}
		mux := http.NewServeMux()
		mux.HandleFunc("GET /config.ign", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(data) })
		server := &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second, WriteTimeout: 10 * time.Second}
		go func() { _ = server.Serve(listener) }()
		defer closeQuietly(server)
		args = append(args, "-smbios", "type=11,value=io.systemd.stub.kernel-cmdline-extra=ignition.config.url=http://"+host+":"+port+"/config.ign ip=eth0:dhcp rd.systemd.mask=flatcar-metadata-hostname.service")
	}
	if _, err = l.cmd(args...); err != nil {
		return err
	}
	if err = l.waitSSH("local"); err != nil {
		return fmt.Errorf("check %s: %w", serial, err)
	}
	return os.WriteFile(l.vmFile("booted"), nil, 0600)
}

func (l *lab) stopVM() error {
	pid, err := l.vmPID()
	if err != nil || pid == 0 {
		return err
	}
	if _, err = l.remote("local", "sudo -n systemctl poweroff --no-block"); err != nil {
		if current, err := l.vmPID(); err != nil || current != pid {
			return err
		}
		proc, err := os.FindProcess(pid)
		if err != nil {
			return err
		}
		if err = proc.Signal(os.Interrupt); err != nil {
			return err
		}
	}
	return l.wait(2*time.Minute, func() error {
		current, err := l.vmPID()
		if err != nil {
			return err
		}
		if current != 0 {
			return errors.New("VM still running")
		}
		return nil
	})
}

func (l *lab) sshArgs(t string) []string {
	host, port := "127.0.0.1", *l.sshPort()
	if t == "azure" {
		host, port = l.AzureIP, 22
	}
	knownHosts := strconv.Quote(strings.ReplaceAll(l.file("ssh/known_hosts"), "%", "%%"))
	connect := "ConnectTimeout=10"
	// On a busy KVM host the SSH banner can take longer than ten seconds
	// during disk servicing. Don't lose a successful stage to that delay.
	if l.Environment == "local" && (l.ACLUpdates || l.cosi != "") {
		connect = "ConnectTimeout=45"
	}
	return []string{"ssh", "-F", "/dev/null", "-o", "BatchMode=yes", "-o", connect,
		"-o", "IdentitiesOnly=yes", "-o", "StrictHostKeyChecking=accept-new",
		"-o", "UserKnownHostsFile=" + knownHosts, "-i", l.file("ssh/key"),
		"-p", strconv.Itoa(port), "core@" + host}
}
func (l *lab) remote(t, cmd string) (string, error) { return l.cmd(append(l.sshArgs(t), cmd)...) }
func (l *lab) interactive(t string) error {
	args := l.sshArgs(t)
	cmd := exec.CommandContext(l.ctx, "ssh", args[1:]...) // #nosec G204 -- local SSH session
	cmd.Stdout = os.Stdout
	cmd.Stdin = os.Stdin
	cmd.Stderr = os.Stderr
	return cmd.Run()
}
func (l *lab) waitSSH(t string) error {
	return l.wait(6*time.Minute, func() error { _, err := l.remote(t, "sudo -n true"); return err })
}
func (l *lab) power(t string, start bool) error {
	if t == "local" || t == "peer" {
		if !start {
			return l.stopVM()
		}
		if l.Environment == "local" {
			ok, err := l.kindExists()
			if err != nil {
				return err
			}
			if !ok {
				return errors.New("missing kind control plane; run up first")
			}
			if err = l.linkKind(); err != nil {
				return err
			}
		}
		if err := l.startVM(); err != nil {
			return err
		}
	} else if err := l.azurePower(start); err != nil || !start {
		return err
	}
	if err := l.waitSSH(t); err != nil {
		return err
	}
	return l.ready(t)
}
