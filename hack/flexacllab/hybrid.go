package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"strings"
	"time"

	"github.com/tidwall/gjson"
)

// WireGuard needs up to 80 bytes of headroom. A tunnel as large as the
// workstation link can pass small packets but stall TLS to the kubelet.
func tunnelMTU(linkMTU int) (int, error) {
	if linkMTU < 576+80 {
		return 0, fmt.Errorf("link MTU %d is too small for the gateway", linkMTU)
	}
	return min(1280, linkMTU-80), nil
}

func (l *lab) detectMTU() (int, error) {
	// Ask the kernel for the outbound route without sending a packet.
	route, err := l.cmd("ip", "-j", "-4", "route", "get", "1.1.1.1")
	if err != nil {
		return 0, err
	}
	link, err := net.InterfaceByName(gjson.Get(route, "0.dev").String())
	if err != nil {
		return 0, err
	}
	return tunnelMTU(link.MTU)
}

func (l *lab) gateway(subnet string) error {
	if err := l.nodepool("pubgw", "--node-count", "1", "--node-vm-size", "Standard_D4s_v6", "--vnet-subnet-id", subnet, "--enable-node-public-ip", "--allowed-host-ports", "51820-51899/udp", "--labels", "net.unbounded-cloud.io/gateway=public"); err != nil {
		return err
	}
	if err := l.site("local-site", "192.168.111.0/24", "10.85.0.0/16"); err != nil {
		return err
	}
	if _, err := l.apply(fmt.Sprintf(`apiVersion: net.unbounded-cloud.io/v1alpha1
kind: GatewayPool
metadata: {name: flex-gw}
spec:
  type: External
  nodeSelector: {net.unbounded-cloud.io/gateway: public}
  tunnelProtocol: WireGuard
  tunnelMTU: %[1]d
---
apiVersion: net.unbounded-cloud.io/v1alpha1
kind: SiteGatewayPoolAssignment
metadata: {name: flex-sites}
spec:
  sites: [azure-site, local-site]
  gatewayPools: [flex-gw]
  tunnelProtocol: WireGuard
  tunnelMTU: %[1]d`, l.TunnelMTU)); err != nil {
		return err
	}
	_, err := l.kubectl("wait", "--for=jsonpath={.status.nodes[*].externalIPs[*]}", "gatewaypool/flex-gw", "--timeout=5m")
	return err
}

const arcBin = "/opt/azcmagent/bin/azcmagent"

// Match only a known failure, never return the credential diagnostic itself.
func (l *lab) arcDiscoveryFailed(t string) bool {
	if l.Environment != "hybrid" || t != "local" || l.Mode != "container" {
		return false
	}
	_, err := l.remote(t, `systemctl is-active --quiet himdsd && sudo -n journalctl -b -u aks-flex-node-bootstrap -n 80 -o cat --no-pager | grep -Fq 'Identity not found'`)
	return err == nil
}

// ACL's /usr and /lib are immutable. Extract the pinned Azure Linux payload
// and put its vendor units in /etc instead of running its RPM scriptlets.
func (l *lab) installArc() error {
	if _, err := l.remote("local", "test -f /etc/systemd/system/himdsd.service && sudo -n test -x "+arcBin); err == nil {
		return nil
	}
	rpm := l.file("azcmagent.rpm")
	if err := l.download("https://packages.microsoft.com/azurelinux/3.0/prod/ms-non-oss/x86_64/Packages/a/azcmagent-1.71.03627-1777.x86_64.rpm", rpm, "15acfbc9ed13da6a5016c9df7b479273f9bdb859d98f989a9b8a8f0701969198"); err != nil {
		return err
	}
	if err := l.stream("local", "cd / && sudo -n cpio -idm --no-absolute-filenames", "rpm2cpio", rpm); err != nil {
		return err
	}
	_, err := l.input(`set -eu
getent group himds >/dev/null || groupadd -r himds
for account in himds arcproxy; do
  getent passwd "$account" >/dev/null || useradd -r -g himds -s /bin/false "$account"
done
chown -R himds:himds /var/opt/azcmagent
install -D -m 644 /opt/azcmagent/datafiles/azcmagent.conf /etc/systemd/system.conf.d/azcmagent.conf
install -m 644 /opt/azcmagent/datafiles/{himdsd*.socket,himdsd.service,arcproxyd.service} /etc/systemd/system/
install -d -m 700 /var/lib/GuestConfig
for pair in GC_Service:gcad GC_Ext:extd; do
  root=/opt/${pair%:*}/GC
  unit=${pair#*:}
  install -d -m 700 "$root/sockets"
  chmod 700 "$root/gc_linux_service" "$root"/*.sh
  sed "s|<EXE_FILE_PATH>|$root/gc_linux_service|g" "$root/service_scripts/$unit.systemd" > "/etc/systemd/system/$unit.service"
done
systemctl daemon-reload
systemctl enable --now himdsd.socket himdsd-https.socket himdsd-ipv6.socket himdsd-https-ipv6.socket himdsd.service arcproxyd.service gcad.service extd.service
`, append(l.sshArgs("local"), "sudo -n bash -s")...)
	return err
}

func (l *lab) arc() error {
	if err := l.installArc(); err != nil {
		return err
	}
	name := l.node("local")
	id := "/subscriptions/" + l.Subscription + "/resourceGroups/" + l.group() + "/providers/Microsoft.HybridCompute/machines/" + name
	show := func() (string, error) {
		out, err := l.remote("local", "sudo -n "+arcBin+" show --json")
		if err != nil || !gjson.Valid(out) {
			return "", errors.New("cannot query Arc on guest")
		}
		return gjson.Get(out, "resourceId").String(), nil
	}
	current, err := show()
	if err != nil {
		return err
	}
	if current == "" {
		token, err := l.cmd("az", "account", "get-access-token", "--resource", "https://management.azure.com/", "--subscription", l.Subscription, "-o", "json")
		if err != nil {
			return err
		}
		cfg := map[string]string{
			"access-token":    gjson.Get(token, "accessToken").String(),
			"tenant-id":       gjson.Get(token, "tenant").String(),
			"subscription-id": l.Subscription, "location": l.Location,
			"resource-group": l.group(), "resource-name": name, "tags": "flexacllab=" + l.Owner,
		}
		if cfg["access-token"] == "" || cfg["tenant-id"] == "" {
			return errors.New("missing Arc onboarding credentials")
		}
		data, err := json.Marshal(cfg)
		if err != nil {
			return err
		}
		cmd := `set -eu; umask 077; conf=$(mktemp --suffix=.json /run/arc.XXXXXXXX); trap 'rm -f "$conf"' EXIT; cat >"$conf"; ` + arcBin + ` connect --config "$conf"`
		if _, err = l.input(string(data), append(l.sshArgs("local"), "sudo -n bash -c "+quote(cmd))...); err != nil {
			return err
		}
		current, err = show()
		if err != nil {
			return err
		}
	}
	if !strings.EqualFold(current, id) {
		return errors.New("guest is attached to a different Arc Machine")
	}
	var principal string
	if err = l.wait(5*time.Minute, func() error {
		var err error
		principal, err = l.az("resource", "show", "--ids", id, "--api-version", "2025-01-13", "--query", "tags.flexacllab=='"+l.Owner+"' && properties.status=='Connected' && identity.principalId")
		if err != nil {
			return err
		}
		if !uuid.MatchString(principal) {
			return errors.New("waiting for Arc identity")
		}
		return nil
	}); err != nil {
		return err
	}
	return l.grant(principal)
}
