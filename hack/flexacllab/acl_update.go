package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/Masterminds/semver/v3"
	guuid "github.com/google/uuid"
	"github.com/tidwall/gjson"
	"k8s.io/apimachinery/pkg/util/wait"
)

const requestKey = "acl.azure.com/update-request"

var statusSchema = regexp.MustCompile(`^1\.[0-9]+$`)

type updateRequest struct {
	Schema    string `json:"schemaVersion"`
	Update    string `json:"nodeUpdateId"`
	ID        string `json:"operationId"`
	Operation string `json:"operation"`
	Version   string `json:"targetVersion,omitempty"`
	Server    string `json:"server,omitempty"`
	App       string `json:"appId,omitempty"`
	Track     string `json:"track,omitempty"`
}

func (r updateRequest) status(raw, phase string) string {
	var s struct {
		Schema          string `json:"schemaVersion"`
		Update          string `json:"nodeUpdateId"`
		ID              string `json:"operationId"`
		Operation, Code string
	}
	if json.Unmarshal([]byte(raw), &s) != nil || !statusSchema.MatchString(s.Schema) || s.Update != r.Update || s.ID != r.ID || s.Operation != phase {
		return ""
	}
	return s.Code
}

type bootIdentity struct{ version, hash, boot, uid, slot string }

func (l *lab) bootIdentity() (bootIdentity, error) {
	var b bootIdentity
	err := l.wait(3*time.Minute, func() error { var err error; b, err = l.readBootIdentity(); return err })
	if err != nil {
		return b, fmt.Errorf("read host and worker identity: %w", err)
	}
	return b, nil
}

func (l *lab) readBootIdentity() (bootIdentity, error) {
	var b bootIdentity
	raw, err := l.remote("local", `. /etc/os-release; echo "$IMAGE_VERSION"; tr ' ' '\n' </proc/cmdline | sed -n 's/^usrhash=//p'; cat /proc/sys/kernel/random/boot_id`)
	if err != nil {
		return b, err
	}
	values := strings.Fields(raw)
	if len(values) != 3 {
		return b, errors.New("expected IMAGE_VERSION, /usr verity hash and boot ID")
	}
	b.version, b.hash, b.boot = values[0], values[1], values[2]
	if _, err = semver.StrictNewVersion(b.version); err != nil {
		return b, errors.New("host IMAGE_VERSION is not SemVer")
	}
	if b.uid, err = l.uid(); err != nil {
		return b, err
	}
	b.slot, err = l.slot()
	return b, err
}

// A freshly provisioned gallery disk may not have a Trident datastore yet.
// After the first stage it must report the active A/B volume. Never return
// the rest of the host status (including the last error or image URL).
func (l *lab) tridentVolume(want string) (string, error) {
	var volume string
	err := l.wait(3*time.Minute, func() error {
		out, err := l.remote("local", `sudo -n trident get status 2>/dev/null | awk '
/^servicingState: / {state=$2}
/^abActiveVolume: / {volume=$2}
/^lastError:/ && $2!="null" {failed=1}
END {if (failed || !state || !volume) exit 1; print state,volume}'`)
		if err != nil {
			return fmt.Errorf("check Trident servicing state, A/B volume and lastError: %w", err)
		}
		state, v, ok := strings.Cut(out, " ")
		if !ok || state != want || !safeName.MatchString(v) || v == "null" {
			return fmt.Errorf("expected Trident state %s with an active volume", want)
		}
		volume = v
		return nil
	})
	return volume, err
}

// Only the lab writes requests. Use a resourceVersion precondition on every
// transition so a race cannot overwrite an unrelated request or a new Node.
func (l *lab) writeUpdate(uid, previous, next, writer string) error {
	var value any
	if next != "" {
		value = next
	}
	args := []string{"patch", "node", l.node("local"), "--type=merge", "--patch-file=/dev/stdin", "--request-timeout=10s"}
	if writer != "" {
		args = append(args, "--as="+writer)
	}
	var lastErr error
	attempted := false
	for range 5 {
		raw, err := l.kubectl("get", "node", l.node("local"), "-ojson", "--request-timeout=10s")
		if err != nil {
			lastErr = err
			continue
		}
		rv := gjson.Get(raw, "metadata.resourceVersion").String()
		if uid == "" || gjson.Get(raw, "metadata.uid").String() != uid || rv == "" {
			return errors.New("worker Node changed or missing metadata")
		}
		current, present := gjson.Get(raw, "metadata.annotations").Map()[requestKey]
		// A lost patch response must not cause a second transition. Never
		// adopt a pre-existing request on the first read.
		if attempted && present == (next != "") && current.String() == next {
			return nil
		}
		if previous == "" && gjson.Get(raw, "spec.unschedulable").Bool() {
			return errors.New("refusing to start an update on a cordoned worker")
		}
		if present != (previous != "") || current.String() != previous {
			return errors.New("unexpected update request; inspect the Node before retrying")
		}
		patch, err := json.Marshal(map[string]any{"metadata": map[string]any{"resourceVersion": rv, "annotations": map[string]any{requestKey: value}}})
		if err != nil {
			return err
		}
		attempted = true
		if _, lastErr = l.kubeInput(string(patch), args...); lastErr == nil {
			return nil
		}
	}
	return fmt.Errorf("patch update request: %w", lastErr)
}

func (l *lab) awaitUpdate(uid string, r updateRequest, phase, want string) error {
	key := "acl.azure.com/update-status"
	if phase == "commit" {
		key = "acl.azure.com/update-commit-status"
	}
	data, err := json.Marshal(r)
	if err != nil {
		return err
	}
	var lastErr error
	err = wait.PollUntilContextTimeout(l.ctx, 5*time.Second, 25*time.Minute, true, func(ctx context.Context) (bool, error) {
		probe := *l
		probe.ctx = ctx
		raw, err := probe.kubectl("get", "node", l.node("local"), "-ojson", "--request-timeout=10s")
		lastErr = err
		if err != nil {
			return false, nil
		}
		if gjson.Get(raw, "metadata.uid").String() != uid {
			return false, errors.New("worker Node replaced during OS update")
		}
		annotations := gjson.Get(raw, "metadata.annotations").Map()
		if annotations[requestKey].String() != string(data) {
			return false, errors.New("update request changed while waiting for Trident")
		}
		code := r.status(annotations[key].String(), phase)
		if phase == "finalize" || phase == "rollback" {
			if r.status(annotations["acl.azure.com/update-commit-status"].String(), "commit") != "" {
				return true, nil
			}
		}
		switch code {
		case want:
			return true, nil
		case "", "InProgress":
			return false, nil
		default:
			if !safeName.MatchString(code) {
				code = "unrecognized status"
			}
			return false, fmt.Errorf("unexpected Trident %s result %s; inspect the guest journal", phase, code)
		}
	})
	if err != nil {
		return fmt.Errorf("await Trident %s: %w", phase, errors.Join(err, lastErr))
	}
	return nil
}

func (l *lab) checkTrident() error {
	return l.wait(3*time.Minute, func() error {
		return l.onHost(`unit=trident-acl-agent.service
systemctl is-enabled --quiet "$unit"
systemctl is-active --quiet "$unit"
cfg=/etc/aks-flex-node/trident-acl-agent/kubeconfig
test "$(stat -c %a "$cfg")" = 600
if grep -Eq '(token:|client-key-data:|client-certificate-data:)' "$cfg"; then exit 1; fi
slot=$(jq -er .activeMachine /etc/aks-flex-node/daemon-state.json)
case "$slot" in kube1|kube2) ;; *) exit 1;; esac
server=$(systemctl show "$unit" -p Environment --value)
for setting in ORCHESTRATION_MODE=annotations KUBERNETES_ANNOTATION_PREFIX=acl.azure.com KUBERNETES_NODE_NAME_SOURCE=kubelet-cert CURRENT_VERSION_KEY=IMAGE_VERSION CURRENT_VERSION_FALLBACK=error KUBERNETES_KUBECONFIG=$cfg; do
  grep -Fqx "TRIDENT_ACL_AGENT_$setting" < <(tr ' ' '\n' <<<"$server")
done
pid=$(systemctl show "$unit" -p MainPID --value)
test "$pid" -gt 1
test /proc/$pid/root/var/lib/kubelet/pki -ef /var/lib/machines/$slot/var/lib/kubelet/pki
grep -q ' /var/lib/kubelet/pki ro,' /proc/$pid/mountinfo
leader=$(machinectl show "$slot" -p Leader --value)
test /proc/$leader/root/run/unbounded/host/machine-id -ef /etc/machine-id
grep -q ' /run/unbounded/host/machine-id ro,' /proc/$leader/mountinfo
nsenter -t "$pid" -m -- env TRIDENT_ACL_AGENT_KUBERNETES_KUBECONFIG="$cfg" TRIDENT_ACL_AGENT_KUBERNETES_NODE_NAME_SOURCE=kubelet-cert TRIDENT_ACL_AGENT_KUBERNETES_KUBELET_CERT_PATH=/var/lib/kubelet/pki/kubelet-client-current.pem trident-acl-agent --validate-connection kubernetes >/dev/null 2>&1`)
	})
}

func (l *lab) testACLUpdate() (result error) {
	if (l.cosi == "") != (l.targetVersion == "") || (l.rollback || l.handoff) && l.cosi == "" {
		return errors.New("supply --cosi and --target-version together for an OS update")
	}
	if err := l.localTestLab(); err != nil {
		return err
	}
	if err := l.onHost(`jq -e '.agent.enableACLUpdates == true' /etc/aks-flex-node/config.json >/dev/null`); err != nil {
		return errors.New("worker must opt in with --acl-updates before testing")
	}
	if err := l.step("Trident and worker identity", l.checkTrident); err != nil {
		return err
	}
	before, err := l.bootIdentity()
	if err != nil {
		return err
	}
	if l.cosi == "" {
		return l.smoke("local")
	}
	f, err := os.Open(filepath.Clean(l.cosi))
	if err != nil {
		return err
	}
	defer closeQuietly(f)
	img, err := readCOSI(f, l.targetVersion)
	if err != nil {
		return err
	}
	if before.hash == img.usrHash || before.version == img.version {
		return errors.New("target must differ from the running image")
	}
	server, stop, err := l.serveCOSI(f, img, before.version)
	if err != nil {
		return err
	}
	defer func() { result = errors.Join(result, stop()) }()
	req := updateRequest{Schema: "1.0", Update: guuid.NewString(), ID: guuid.NewString(), Operation: "stage", Server: server.url + "/v1/update", App: updateApp, Version: img.version, Track: "pin-" + img.version}
	var previous, writer string
	if l.handoff {
		role := "flex-update-" + randomID(6)
		// kubectl patch also fetches the named Node before sending the patch.
		if _, err = l.kubectl("create", "clusterrole", role, "--verb=get,patch", "--resource=nodes", "--resource-name="+l.node("local")); err != nil {
			return err
		}
		defer func() { result = errors.Join(result, l.cleanupWriters(role)) }()
		writer = role + "-second"
		if err = l.step("Failed stage and writer handoff", func() error { return l.handoffWriters(role, before, req, server) }); err != nil {
			return err
		}
	}
	issue := func() error {
		data, err := json.Marshal(req)
		if err != nil {
			return err
		}
		if err = l.writeUpdate(before.uid, previous, string(data), writer); err != nil {
			return err
		}
		previous = string(data)
		return l.awaitUpdate(before.uid, req, req.Operation, "Success")
	}
	if err = l.step("Stage "+img.version, issue); err != nil {
		return err
	}
	if !server.checked.Load() || !server.downloaded.Load() {
		return errors.New("stage did not fetch the pinned COSI from the lab server")
	}
	staged, err := l.bootIdentity()
	if err != nil {
		return err
	}
	if staged != before {
		return errors.New("stage changed the running worker")
	}
	volume, err := l.tridentVolume("ab-update-staged")
	if err != nil {
		return err
	}
	originalVolume := volume
	req.Operation = "finalize"
	req.ID = guuid.NewString()
	for {
		if _, err = l.kubectl("drain", l.node("local"), "--ignore-daemonsets", "--delete-emptydir-data", "--timeout=5m"); err != nil {
			return fmt.Errorf("drain local worker: %w", err)
		}
		if err = l.step(req.Operation, issue); err != nil {
			return err
		}
		if err = l.step("Post-reboot commit", func() error { return l.awaitUpdate(before.uid, req, "commit", "Success") }); err != nil {
			return err
		}
		if err = l.waitSSH("local"); err != nil {
			return err
		}
		if err = l.ready("local"); err != nil {
			return err
		}
		current, err := l.bootIdentity()
		if err != nil {
			return err
		}
		if current.boot == staged.boot || current.uid != before.uid || current.slot != before.slot {
			return errors.New("expected a host reboot with the same Node and worker slot")
		}
		version, hash := img.version, img.usrHash
		if req.Operation == "rollback" {
			version, hash = before.version, before.hash
		}
		if current.version != version || current.hash != hash {
			return errors.New("booted IMAGE_VERSION or /usr verity hash does not match the expected image")
		}
		active, err := l.tridentVolume("provisioned")
		if err != nil {
			return err
		}
		if active == volume || (req.Operation == "rollback" && active != originalVolume) {
			return errors.New("unexpected active A/B volume after commit")
		}
		volume = active
		l.row("Verified boot", version+" · "+active)
		if err = l.checkTrident(); err != nil {
			return err
		}
		if _, err = l.kubectl("uncordon", l.node("local")); err != nil {
			return err
		}
		if err = l.smoke("local"); err != nil {
			return err
		}
		if !l.rollback || req.Operation == "rollback" {
			break
		}
		staged = current
		req = updateRequest{Schema: "1.0", Update: guuid.NewString(), ID: guuid.NewString(), Operation: "rollback"}
	}
	return l.writeUpdate(before.uid, previous, "", writer)
}

// Exercise the host contract with two independent Kubernetes identities. The
// first writer must finish, retract its request and lose patch access before
// the second receives access. Neither writer needs host credentials.
func (l *lab) handoffWriters(role string, before bootIdentity, req updateRequest, s *omaha) error {
	first := role + "-first"
	bind := func(user string) error {
		_, err := l.kubectl("create", "clusterrolebinding", role, "--clusterrole="+role, "--user="+user)
		if err != nil {
			return err
		}
		return l.wait(time.Minute, func() error {
			out, err := l.kubectl("auth", "can-i", "patch", "node/"+l.node("local"), "--as="+user)
			if err != nil || out != "yes" {
				return errors.New("waiting for writer patch permission")
			}
			return nil
		})
	}
	if err := bind(first); err != nil {
		return err
	}
	req.ID, req.Update, req.Track = guuid.NewString(), guuid.NewString(), "pin-empty"
	data, err := json.Marshal(req)
	if err != nil {
		return err
	}
	if err = l.writeUpdate(before.uid, "", string(data), first); err != nil {
		return err
	}
	if err = l.awaitUpdate(before.uid, req, "stage", "OperationFailed"); err != nil {
		return err
	}
	if !s.emptyTrack.Load() || s.downloaded.Load() {
		return errors.New("expected a check on the empty track without a download")
	}
	if err = l.writeUpdate(before.uid, string(data), "", first); err != nil {
		return err
	}
	if _, err = l.kubectl("delete", "clusterrolebinding", role); err != nil {
		return err
	}
	if err = l.wait(time.Minute, func() error {
		out, err := l.kubectl("auth", "can-i", "patch", "node/"+l.node("local"), "--as="+first)
		if err == nil || (out != "no" && !strings.HasPrefix(out, "no - ")) {
			return errors.New("cannot confirm the previous writer lost patch permission")
		}
		return nil
	}); err != nil {
		return err
	}
	after, err := l.bootIdentity()
	if err != nil {
		return err
	}
	if after != before {
		return errors.New("failed stage changed the running worker")
	}
	return bind(role + "-second")
}

func (l *lab) cleanupWriters(role string) error {
	cleanup := *l
	ctx, cancel := context.WithTimeout(context.WithoutCancel(l.ctx), time.Minute)
	defer cancel()
	cleanup.ctx = ctx
	_, err := cleanup.kubectl("delete", "clusterrolebinding/"+role, "clusterrole/"+role, "--ignore-not-found")
	return err
}
