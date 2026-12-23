package sandbox

import (
	"fmt"
	"slices"
)

// firewalls are the programs in a node that can set a rule. The kernel looks at the rules of all
// of them, but not every kernel lets every program work. The first is the one that kind picked.
// Without root that is often the older one, which needs a module that only root can load.
var firewalls = []string{"iptables", "iptables-nft", "iptables-legacy"}

// setEgress cuts pods off from everything outside of the cluster, or connects them again. The
// rule sits in the node, below any NetworkPolicy the app may bring along. Images are pulled by
// the node itself and are not affected. run starts a program in the node.
func setEgress(allow bool, run func(program string, args ...string) error) error {
	with := func(program string, action ...string) error {
		return run(program, slices.Concat([]string{"-w"}, action,
			[]string{"-s", podSubnet, "!", "-d", podSubnet, "-j", "REJECT", "--reject-with", "icmp-port-unreachable"})...)
	}
	for _, program := range firewalls {
		if with(program, "-C", "FORWARD") != nil {
			continue
		}
		if allow {
			return with(program, "-D", "FORWARD")
		}
		return nil // cut off already
	}
	if allow {
		return nil
	}
	var first error
	for _, program := range firewalls {
		err := with(program, "-I", "FORWARD", "1")
		if err == nil {
			return nil
		}
		if first == nil {
			first = err
		}
	}
	return fmt.Errorf("could not cut the test cluster off from the network: %w\n"+
		"The kernel module for that may be missing: sudo modprobe iptable_filter\n"+
		"Or let the app reach the network with --allow-egress", inItsWords(first))
}
