package main

import (
	"errors"
	"fmt"
	"net"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/tidwall/gjson"
)

const role = "Azure Kubernetes Service Flex Node Agent Role"

func (l *lab) group() string { return "rg-" + l.name() }
func (l *lab) clusterID() string {
	return "/subscriptions/" + l.Subscription + "/resourceGroups/" + l.group() + "/providers/Microsoft.ContainerService/managedClusters/" + l.name()
}
func (l *lab) imageID(platform string) string {
	return "/SharedGalleries/" + l.Gallery + "/Images/acl-1es-eval-" + platform + "/Versions/" + l.Build
}
func (l *lab) az(args ...string) (string, error) {
	if !uuid.MatchString(l.Subscription) {
		return "", errors.New("missing original Azure subscription")
	}
	return l.cmd(append(append([]string{"az"}, args...), "--only-show-errors", "--subscription", l.Subscription, "-o", "tsv")...)
}
func (l *lab) resource(args ...string) (string, error) { return l.az(append(args, "-g", l.group())...) }
func (l *lab) create(args ...string) error {
	_, err := l.resource(append(args, "--query", "id")...)
	return err
}

func (l *lab) checkAzure() error {
	if l.Subscription == "" {
		sub, err := l.cmd("az", "account", "show", "--query", "id", "-o", "tsv")
		if err != nil {
			return fmt.Errorf("run az login: %w", err)
		}
		l.Subscription = sub
	}
	if l.Environment != "local" {
		versions, err := l.cmd("az", "version", "-o", "json")
		if err != nil {
			return err
		}
		if !supportedAzureCLI(gjson.Get(versions, "azure-cli").String(), gjson.Get(versions, "extensions.aks-preview").String()) {
			return errors.New("install Azure CLI 2.90+ and aks-preview 22.0.0b8 or newer")
		}
		for _, feature := range []string{"AKSFlexNodePreview", "PutMachinePreview"} {
			status, err := l.az("feature", "show", "--namespace", "Microsoft.ContainerService", "--name", feature, "--query", "properties.state")
			if err != nil {
				return err
			}
			if status != "Registered" {
				return fmt.Errorf("register %s in Microsoft.ContainerService", feature)
			}
		}
		providers := []string{"Microsoft.ContainerService"}
		if l.Environment == "hybrid" {
			providers = append(providers, "Microsoft.HybridCompute", "Microsoft.GuestConfiguration", "Microsoft.HybridConnectivity")
		}
		for _, provider := range providers {
			status, err := l.az("provider", "show", "-n", provider, "--query", "registrationState")
			if err != nil {
				return err
			}
			if status != "Registered" {
				return fmt.Errorf("register provider %s", provider)
			}
		}
		if id, err := l.az("role", "definition", "list", "--name", role, "--query", "[0].id"); err != nil || id == "" {
			return errors.New("missing Flex Node Agent role")
		}
	}
	for _, target := range l.targets() {
		platform := "mshv"
		if target == "local" {
			if l.Image != "" {
				continue
			}
			platform = "kvm"
		}
		build, err := l.az("sig", "image-version", "show-shared", "-l", l.Location, "--gallery-unique-name", l.Gallery, "--gallery-image-definition", "acl-1es-eval-"+platform, "--gallery-image-version", l.Build, "--query", "name")
		if err != nil || build != l.Build {
			return fmt.Errorf("check access to %s in %s", l.imageID(platform), l.Location)
		}
		l.row("ACL gallery · "+platform, build)
	}
	_, err := l.ownedGroup()
	return err
}

func supportedAzureCLI(cli, preview string) bool {
	// Azure CLI publishes its extension previews as Python beta versions.
	parse := func(s string) [4]int {
		fields := regexp.MustCompile(`^(\d+)\.(\d+)\.(\d+)(?:b(\d+))?$`).FindStringSubmatch(s)
		if fields == nil {
			return [4]int{}
		}
		var result [4]int
		for i, field := range fields[1:] {
			if field == "" {
				result[i] = 1 << 30
				continue
			}
			n, err := strconv.Atoi(field)
			if err != nil {
				return [4]int{}
			}
			result[i] = n
		}
		return result
	}
	core, ext := parse(cli), parse(preview)
	return slices.Compare(core[:], []int{2, 90, 0, 1 << 30}) >= 0 && slices.Compare(ext[:], []int{22, 0, 0, 8}) >= 0
}

func (l *lab) ownedGroup() (bool, error) {
	exists, err := l.az("group", "exists", "-n", l.group())
	if err != nil {
		return false, err
	}
	if exists == "false" {
		return false, nil
	}
	if exists != "true" {
		return false, errors.New("unexpected resource group response")
	}
	tag, err := l.az("group", "show", "-n", l.group(), "--query", "tags.flexacllab")
	if err != nil {
		return false, err
	}
	if tag != l.Owner {
		return false, fmt.Errorf("refusing to manage %s: ownership tag mismatch", l.group())
	}
	return true, nil
}
func (l *lab) ensureGroup() error {
	exists, err := l.ownedGroup()
	if err != nil || exists {
		return err
	}
	if _, err = os.Stat(l.kubeconfig()); err == nil {
		return errors.New("saved Azure group disappeared; run down before creating a new cluster")
	}
	if _, err = l.az("group", "create", "-n", l.group(), "-l", l.Location, "--tags", "flexacllab="+l.Owner, "--query", "name"); err != nil {
		return err
	}
	if ok, err := l.ownedGroup(); err != nil || !ok {
		return errors.New("could not confirm resource group ownership")
	}
	return nil
}
func (l *lab) deleteGroup() error {
	exists, err := l.ownedGroup()
	if err != nil || !exists {
		return err
	}
	_, err = l.az("group", "delete", "-n", l.group(), "--yes")
	return err
}

func (l *lab) aksUp() error {
	vnet, err := l.resource("network", "vnet", "list", "--query", "[?name=='flex-net'].id | [0]")
	if err != nil {
		return err
	}
	if vnet == "" {
		if err = l.create("network", "vnet", "create", "-n", "flex-net", "--address-prefixes", "10.81.0.0/16", "--subnet-name", "aks", "--subnet-prefixes", "10.81.1.0/24"); err != nil {
			return err
		}
	}
	subnet, err := l.resource("network", "vnet", "subnet", "show", "--vnet-name", "flex-net", "-n", "aks", "--query", "id")
	if err != nil {
		return err
	}
	cluster, err := l.resource("aks", "list", "--query", "[?name=='"+l.name()+"'].id | [0]")
	if err != nil {
		return err
	}
	if cluster == "" {
		if err = l.create("aks", "create", "-n", l.name(), "-l", l.Location,
			"--enable-aad", "--kubernetes-version", "1.36.2", "--network-plugin", "none",
			"--node-count", "1", "--node-vm-size", "Standard_D4s_v6", "--vnet-subnet-id", subnet,
			"--pod-cidr", "10.83.0.0/16", "--service-cidr", "10.84.0.0/16",
			"--dns-service-ip", "10.84.0.10", "--ssh-key-value", l.file("ssh/key.pub")); err != nil {
			return err
		}
	}
	if _, err = l.resource("aks", "get-credentials", "-n", l.name(), "--admin", "--file", l.kubeconfig(), "--overwrite-existing"); err != nil {
		return err
	}
	if err = os.Chmod(l.kubeconfig(), 0600); err != nil {
		return err
	}
	// The installer creates CRDs before deploying the controllers.
	if _, err = l.kubectl("-n", "unbounded-system", "get", "deployment/unbounded-operator", "deployment/unbounded-net-controller", "crd/sites.unbounded-cloud.io"); err != nil {
		archive := l.file("unbounded.tgz")
		if err = l.download("https://github.com/Azure/unbounded/releases/download/v0.21.0/kubectl-unbounded-linux-amd64.tar.gz", archive, "468880f51a01880f6220b3b6f846d27d01a544b47c6a375dada3ca9c350d5db9"); err != nil {
			return err
		}
		if _, err = l.cmd("tar", "-xzf", archive, "-C", l.file(""), "kubectl-unbounded"); err != nil {
			return err
		}
		if _, err = l.cmd(l.file("kubectl-unbounded"), "install", "--kubeconfig", l.kubeconfig()); err != nil {
			return err
		}
	}
	if err = l.site("azure-site", "10.81.0.0/16", "10.83.0.0/16"); err != nil {
		return err
	}
	if _, err = l.kubectl("wait", "--for=condition=Ready", "nodes", "-l", "kubernetes.azure.com/mode=system", "--timeout=5m"); err != nil {
		return err
	}
	version, err := l.resource("aks", "show", "-n", l.name(), "--query", "currentKubernetesVersion")
	if err != nil {
		return err
	}
	if err = l.nodepool(pool, "--vm-set-type", "FlexNodes", "--kubernetes-version", version, "--max-pods", "250", "--max-unavailable", "1"); err != nil {
		return err
	}
	if l.Environment == "hybrid" {
		if err = l.gateway(subnet); err != nil {
			return err
		}
	}
	_, err = l.kubectl("get", "crd", "machineoperations.unbounded-cloud.io", "machineoperationcredentials.unbounded-cloud.io")
	return err
}

func (l *lab) site(name, nodes, pods string) error {
	_, err := l.apply(fmt.Sprintf(`apiVersion: unbounded-cloud.io/v1alpha3
kind: Site
metadata: {name: %s}
spec:
  nodeCidrs: [%s]
  podCidrAssignments: [{assignmentEnabled: true, cidrBlocks: [%s]}]
  manageCniPlugin: true`, name, nodes, pods))
	return err
}
func (l *lab) nodepool(name string, args ...string) error {
	status, err := l.resource("aks", "nodepool", "list", "--cluster-name", l.name(), "--query", "[?name=='"+name+"'].provisioningState | [0]")
	if err != nil {
		return err
	}
	if status == "Succeeded" {
		return nil
	}
	if status != "" {
		return fmt.Errorf("pool %s is %s; check the latest AKS operation", name, status)
	}
	return l.create(append([]string{"aks", "nodepool", "add", "--cluster-name", l.name(), "-n", name, "--mode", "User"}, args...)...)
}

func (l *lab) azureVM() error {
	name := l.node("azure")
	vm, err := l.resource("vm", "list", "--query", "[?name=='"+name+"'].id | [0]")
	if err != nil {
		return err
	}
	if vm == "" {
		data, err := l.ignition("azure")
		if err != nil {
			return err
		}
		if err = os.WriteFile(l.file("azure.ign"), data, 0600); err != nil {
			return err
		}
		if err = l.create("network", "vnet", "subnet", "create", "--vnet-name", "flex-net", "-n", "flex", "--address-prefixes", "10.81.2.0/24"); err != nil {
			return err
		}
		if err = l.create("network", "nsg", "create", "-n", "flex-ssh"); err != nil {
			return err
		}
		if err = l.create("network", "nsg", "rule", "create", "--nsg-name", "flex-ssh", "-n", "lab-ssh",
			"--priority", "110", "--direction", "Inbound", "--protocol", "Tcp", "--access", "Allow",
			"--source-address-prefixes", "CorpNetPublic", "--destination-port-ranges", "22"); err != nil {
			return err
		}
		if err = l.create("vm", "create", "-n", name, "--size", "Standard_D4s_v6", "--image", l.imageID("mshv"),
			"--vnet-name", "flex-net", "--subnet", "flex", "--nsg", "flex-ssh", "--public-ip-sku", "Standard",
			"--assign-identity", "--custom-data", l.file("azure.ign"), "--admin-username", "core",
			"--ssh-key-values", l.file("ssh/key.pub")); err != nil {
			return err
		}
	}
	if err = l.azurePower(true); err != nil {
		return err
	}
	principal, err := l.resource("vm", "show", "-n", name, "--query", "identity.principalId")
	if err != nil {
		return err
	}
	return l.grant(principal)
}

func (l *lab) azurePower(start bool) error {
	if ok, err := l.ownedGroup(); err != nil || !ok {
		return errors.New("cannot verify lab resource group")
	}
	name := l.node("azure")
	power, err := l.resource("vm", "show", "-d", "-n", name, "--query", "powerState")
	if err != nil {
		return err
	}
	if !start {
		if power == "VM deallocated" {
			return nil
		}
		return l.create("vm", "deallocate", "-n", name)
	}
	if power != "VM running" {
		if err = l.create("vm", "start", "-n", name); err != nil {
			return err
		}
	}
	ip, err := l.resource("vm", "show", "-d", "-n", name, "--query", "publicIps")
	if err != nil {
		return err
	}
	if net.ParseIP(ip) == nil {
		return errors.New("no public IP on Azure worker")
	}
	l.AzureIP = ip
	return l.save()
}

func (l *lab) grant(principal string) error {
	if !uuid.MatchString(principal) {
		return errors.New("managed identity not available")
	}
	args := []string{"--scope", l.clusterID() + "/agentPools/" + pool, "--role", role, "--assignee-object-id", principal}
	assignment, err := l.az(append([]string{"role", "assignment", "list", "--fill-principal-name", "false", "--fill-role-definition-name", "false", "--query", "[0].id"}, args...)...)
	if err != nil || assignment != "" {
		return err
	}
	_, err = l.az(append([]string{"role", "assignment", "create", "--assignee-principal-type", "ServicePrincipal", "--query", "id"}, args...)...)
	return err
}

func (l *lab) registration(t string) error {
	node := l.node(t)
	if l.Environment == "local" {
		machine, err := l.kubectl("-n", "kube-system", "get", "cm/aks-flex-machines", "-o", `jsonpath={.data.`+node+`\.json}`)
		if err != nil {
			return err
		}
		if gjson.Get(machine, "name").String() != node {
			return errors.New("missing controller Machine")
		}
		// The local controller serves pre-created goals and deliberately ignores
		// status PATCHes. Only the agent writes the applied settings version.
		applied, err := l.remote(t, `sudo -n jq -er '.appliedSettingsVersion' /etc/aks-flex-node/daemon-state.json`)
		if err != nil {
			return fmt.Errorf("read applied Machine settings: %w", err)
		}
		if applied == "" || applied != gjson.Get(machine, "properties.eTag").String() {
			return errors.New("controller Machine settings not applied by agent")
		}
		return nil
	}
	url := "https://management.azure.com" + l.clusterID() + "/agentPools/" + pool + "/machines?api-version=2025-10-02-preview"
	id, err := l.az("rest", "--method", "get", "--url", url, "--query", "value[?properties.kubernetes.nodeName=='"+node+"' && properties.provisioningState=='Succeeded'].id | [0]")
	if err != nil {
		return err
	}
	if id == "" {
		return errors.New("ARM Machine not Succeeded")
	}
	projected, err := l.kubectl("get", "machines.unbounded-cloud.io", node, "-ojson")
	if err != nil {
		return err
	}
	if !strings.EqualFold(gjson.Get(projected, `metadata.annotations.kubernetes\.azure\.com/aks-machine-resource-id`).String(), id) || gjson.Get(projected, `metadata.labels.kubernetes\.azure\.com/aks-agent-pool`).String() != pool {
		return errors.New("projected Machine does not match ARM Machine and pool")
	}
	return nil
}

func (l *lab) ready(t string) error {
	node := "node/" + l.node(t)
	for _, cond := range []string{"create", "condition=Ready"} {
		if _, err := l.kubectl("wait", "--for="+cond, node, "--timeout=10m"); err != nil {
			return fmt.Errorf("%s not Ready; inspect flexacllab logs %s: %w", node, t, err)
		}
	}
	actual, err := l.runningID(t)
	if err != nil {
		return err
	}
	if actual == "" || actual != l.Expected[t] {
		return errors.New("running agent does not match expected artifact")
	}
	if l.Environment == "local" {
		if err = l.approveServingCertificate(); err != nil {
			return err
		}
	}
	return l.wait(3*time.Minute, func() error { return l.registration(t) })
}
