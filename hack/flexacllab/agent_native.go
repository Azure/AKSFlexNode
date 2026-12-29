package main

import (
	"errors"
	"fmt"
	"os"
	"strings"
)

const member = "aks-flex-node-linux-amd64"

func (l *lab) nativeArtifact(sel selection, source string, a *artifact) error {
	binary := l.file(member)
	a.archive = l.file("agent.tgz")
	var err error
	switch {
	case sel.Version != "":
		if _, err = l.cmd("gh", "release", "download", sel.Version, "-R", "Azure/AKSFlexNode", "-p", member+".tar.gz", "-p", "checksums.txt", "--clobber", "-D", l.file("")); err != nil {
			return err
		}
		a.archive = l.file(member + ".tar.gz")
		sums, err := os.ReadFile(l.file("checksums.txt"))
		if err != nil {
			return err
		}
		digest, err := checksum(a.archive)
		if err != nil {
			return err
		}
		if !strings.Contains("\n"+string(sums)+"\n", "\n"+digest+"  "+member+".tar.gz\n") {
			return errors.New("release checksum mismatch")
		}
		if _, err = l.cmd("tar", "-xzf", a.archive, "-C", l.file(""), member); err != nil {
			return err
		}
	case sel.Binary != "":
		if _, err = l.cmd("cp", sel.Binary, binary); err != nil {
			return err
		}
	default:
		if _, err = l.invoke(nil, source, "go", "build", "-trimpath", "-o", binary, "./cmd/aks-flex-node"); err != nil {
			return err
		}
	}
	if sel.Version == "" {
		if _, err = l.cmd("tar", "-czf", a.archive, "-C", l.file(""), member); err != nil {
			return err
		}
	}
	a.id, err = checksum(binary)
	if err != nil {
		return err
	}
	a.archiveHash, err = checksum(a.archive)
	return err
}

func (l *lab) uploadNative(t string, a artifact) error {
	f, err := os.Open(a.archive)
	if err != nil {
		return err
	}
	defer closeQuietly(f)
	return l.put(t, "/run/flex-agent.tgz", f)
}

func (l *lab) upgradeNative(t string, a artifact) error {
	if err := l.uploadNative(t, a); err != nil {
		return err
	}
	cmd := fmt.Sprintf(`set -eu
dir=$(mktemp -d /var/tmp/flex.XXXXXXXX)
trap 'rm -rf "$dir" /run/flex-agent.tgz' EXIT
cd "$dir"
tar -xOzf /run/flex-agent.tgz %s >candidate
echo '%s  candidate' | sha256sum -c -
chmod 700 candidate
./candidate agent-upgrade --preflight
./candidate agent-upgrade`, member, a.id)
	_, err := l.remote(t, "sudo -n bash -c "+quote(cmd))
	return err
}
