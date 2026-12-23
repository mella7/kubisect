package sandbox

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"sigs.k8s.io/kind/pkg/exec"
)

// kernel does what a node does with firewall rules. Only some of the programs work with it.
type kernel struct {
	supports []string
	rules    []string
}

func (k *kernel) run(program string, args ...string) error {
	if !slices.Contains(k.supports, program) {
		return &exec.RunError{Output: []byte("can't initialize iptables table `filter': Table does not exist\n"), Inner: errors.New("exit status 3")}
	}
	at := slices.Index(k.rules, program)
	switch {
	case slices.Contains(args, "-I"):
		k.rules = append(k.rules, program)
	case at < 0:
		return errors.New("no such rule")
	case slices.Contains(args, "-D"):
		k.rules = slices.Delete(k.rules, at, at+1)
	}
	return nil
}

// Without root, nobody loads the module that the older iptables needs. The newer one is there
// as well then.
func TestNetworkIsCutOffWithWhateverWorks(t *testing.T) {
	for want, k := range map[string]*kernel{
		"iptables":        {supports: []string{"iptables", "iptables-nft"}},
		"iptables-nft":    {supports: []string{"iptables-nft"}},
		"iptables-legacy": {supports: []string{"iptables-legacy"}},
	} {
		for range 2 { // the second time, it is cut off already
			if err := setEgress(false, k.run); err != nil || !slices.Equal(k.rules, []string{want}) {
				t.Errorf("rules set by %v, want %s, error %v", k.rules, want, err)
			}
		}
		if err := setEgress(true, k.run); err != nil || len(k.rules) > 0 {
			t.Errorf("connected again, but there are rules by %v, error %v", k.rules, err)
		}
	}
}

func TestNetworkThatCannotBeCutOff(t *testing.T) {
	k := &kernel{}
	err := setEgress(false, k.run)
	if err == nil {
		t.Fatal("no error, the pods can reach everything")
	}
	for _, part := range []string{"Table does not exist", "sudo modprobe iptable_filter", "--allow-egress"} {
		if !strings.Contains(err.Error(), part) {
			t.Errorf("%q does not mention %s", err, part)
		}
	}
	if err := setEgress(true, k.run); err != nil {
		t.Errorf("nothing to cut off, but: %v", err)
	}
}
