package smi

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/rbln-sw/rblnlib-go/pkg/device"
	system "github.com/rbln-sw/rblnlib-go/pkg/system/v1"
)

const a = "0000:01:00.0"
const b = "0000:02:00.0"

func smiFixture(t *testing.T) *Client {
	t.Helper()
	c, err := New(Options{Binary: "test-smi", LockPath: filepath.Join(t.TempDir(), "rsd.lock")})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestVersionCommand(t *testing.T) {
	const binary = "/opt/driver tools/custom-smi"
	const root = "/host root"
	for _, tc := range []struct {
		name string
		opts Options
		want []string
	}{
		{"configured executable", Options{Binary: binary}, []string{binary, "--version"}},
		{"host default", Options{HostRoot: root}, []string{"chroot", root, "rbln-smi", "--version"}},
		{"host configured executable", Options{HostRoot: root, Binary: binary}, []string{"chroot", root, binary, "--version"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, err := New(tc.opts)
			if err != nil {
				t.Fatal(err)
			}
			c.run = func(_ context.Context, cmd *exec.Cmd) ([]byte, error) {
				if !reflect.DeepEqual(cmd.Args, tc.want) {
					t.Fatalf("command args = %q, want %q", cmd.Args, tc.want)
				}
				return []byte("1.0"), nil
			}
			if _, err := c.Version(context.Background()); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func payload(address string, index any, group int, memory string) string {
	return fmt.Sprintf(`{"device":"rbln%s","name":"RBLN-Test","npu":%v,"group_id":"%d","pci":{"bus_id":%q,"dev":"0x1220","numa_node":-1,"link_width":"16"},"memory":{"total":%q},"status":"normal"}`, address[5:7], index, group, address, memory)
}

func TestInventoryScalarCompatibilityAndPresence(t *testing.T) {
	for _, index := range []string{"0", `"0"`} {
		c := smiFixture(t)
		c.run = func(context.Context, *exec.Cmd) ([]byte, error) {
			return []byte(`{"KMD_version":"4.0","devices":[` + payload(a, index, 0, "9007199254740993") + `]}`), nil
		}
		s, err := c.ListDevices(context.Background())
		if err != nil || len(s.Devices) != 1 {
			t.Fatalf("inventory: %+v %v", s, err)
		}
		d := s.Devices[0]
		if d.Index == nil || *d.Index != 0 || d.MemoryTotalBytes == nil || *d.MemoryTotalBytes != 9007199254740993 || d.State != system.StateUnknown {
			t.Fatalf("value contract: %+v", d)
		}
	}
	c := smiFixture(t)
	c.run = func(context.Context, *exec.Cmd) ([]byte, error) {
		return []byte(`{"devices":[` + payload(a, 0, 0, "N/A") + `]}`), nil
	}
	s, err := c.ListDevices(context.Background())
	if err != nil || s.Devices[0].MemoryTotalBytes != nil || s.Err() == nil {
		t.Fatalf("unavailable memory became zero: %+v %v", s, err)
	}
	for _, data := range []string{`{}`, `{"devices":null}`, `not json`} {
		c.run = func(context.Context, *exec.Cmd) ([]byte, error) { return []byte(data), nil }
		if _, err := c.ListDevices(context.Background()); !errors.Is(err, system.ErrInvalidData) {
			t.Fatalf("invalid JSON accepted: %q %v", data, err)
		}
	}
}

func TestRSDUsesStablePCISelectorsAndVerifiesExactMembership(t *testing.T) {
	c := smiFixture(t)
	created := false
	var commands [][]string
	c.run = func(_ context.Context, cmd *exec.Cmd) ([]byte, error) {
		args := cmd.Args[1:]
		if len(args) == 2 && args[0] == "group" && args[1] == "--help" {
			return []byte("Attach devices using PCI addresses or device index"), nil
		}
		switch strings.Join(args, " ") {
		case "-j":
			return []byte(`{"devices":[` + payload(a, 5, 0, "8") + `,` + payload(b, 9, 0, "8") + `]}`), nil
		case "-g -j":
			group := 0
			if created {
				group = 1
			}
			return []byte(`{"devices":[` + payload(a, 0, group, "8") + `,` + payload(b, 1, group, "8") + `]}`), nil
		default:
			commands = append(commands, append([]string(nil), args...))
			created = true
			return nil, nil
		}
	}
	g, err := c.RecreateGroup(context.Background(), []string{a, b})
	if err != nil {
		t.Fatal(err)
	}
	if g.ID != 1 || g.Node.Path != "/dev/rsd1" || !reflect.DeepEqual(commands, [][]string{{"group", "-c", "1", "-a", a + "," + b}}) {
		t.Fatalf("stable selector mismatch: %+v %v", g, commands)
	}
	// Kubelet may allocate the same devices again for the next container.
	// The first response still refers to this device node.
	reused, err := c.RecreateGroup(context.Background(), []string{b, a})
	if err != nil || !reflect.DeepEqual(reused, g) || len(commands) != 1 {
		t.Fatalf("repeated allocation: group=%+v err=%v commands=%v", reused, err, commands)
	}
}

func TestRSDRefusesPartialSelectionBeforeMutation(t *testing.T) {
	for _, missing := range []bool{false, true} {
		c := smiFixture(t)
		c.run = func(_ context.Context, cmd *exec.Cmd) ([]byte, error) {
			args := cmd.Args[1:]
			if len(args) == 2 && args[0] == "group" && args[1] == "--help" {
				return []byte("Attach devices using PCI addresses or device index"), nil
			}
			if args[0] == "group" {
				t.Fatal("must not mutate")
			}
			if missing {
				return []byte(`{"devices":[]}`), nil
			}
			return []byte(`{"devices":[` + payload(a, 0, 2, "8") + `,` + payload(b, 1, 2, "8") + `]}`), nil
		}
		_, err := c.RecreateGroup(context.Background(), []string{a})
		want := system.ErrConflict
		if missing {
			want = system.ErrNotReady
		}
		if !errors.Is(err, want) {
			t.Fatalf("missing=%v: %v", missing, err)
		}
	}
}

func TestRSDReadbackFailureAndCommandErrorNeverReplay(t *testing.T) {
	for _, commandFails := range []bool{true, false} {
		c := smiFixture(t)
		writes := 0
		c.run = func(_ context.Context, cmd *exec.Cmd) ([]byte, error) {
			args := cmd.Args[1:]
			if len(args) == 2 && args[0] == "group" && args[1] == "--help" {
				return []byte("Attach devices using PCI addresses or device index"), nil
			}
			if args[0] == "group" {
				writes++
				if commandFails {
					return nil, context.DeadlineExceeded
				}
				return nil, nil
			}
			return []byte(`{"devices":[` + payload(a, 5, 0, "8") + `]}`), nil
		}
		_, err := c.RecreateGroup(context.Background(), []string{a})
		if !errors.Is(err, system.ErrIndeterminate) || writes != 1 {
			t.Fatalf("uncertain write replayed: %v writes=%d", err, writes)
		}
	}
}

const c3 = "0000:03:00.0"

// releaseFixture serves a grouped inventory from groups (address -> group ID).
// A destroy command records its arguments and, when apply is set, moves the
// members of the destroyed groups to group 0; fail makes it return an error.
func releaseFixture(t *testing.T, groups map[string]int, apply bool, fail error) (*Client, *[][]string) {
	t.Helper()
	c := smiFixture(t)
	commands := [][]string{}
	c.run = func(_ context.Context, cmd *exec.Cmd) ([]byte, error) {
		args := cmd.Args[1:]
		if strings.Join(args, " ") == "-g -j" {
			entries := []string{}
			for i, address := range []string{a, b, c3} {
				if g, ok := groups[address]; ok {
					entries = append(entries, payload(address, i, g, "8"))
				}
			}
			return []byte(`{"devices":[` + strings.Join(entries, ",") + `]}`), nil
		}
		if len(args) != 3 || args[0] != "group" || args[1] != "-d" {
			t.Fatalf("unexpected command %v", args)
		}
		commands = append(commands, append([]string(nil), args...))
		if fail != nil {
			return nil, fail
		}
		for _, id := range strings.Split(args[2], ",") {
			for address, g := range groups {
				if apply && fmt.Sprint(g) == id {
					groups[address] = 0
				}
			}
		}
		return nil, nil
	}
	return c, &commands
}

// A claim's functions must leave every private group in one command, while an
// unrelated group stays. Releasing again has nothing to do.
func TestRSDReleaseDestroysEveryPrivateGroupHoldingTheRequest(t *testing.T) {
	c, commands := releaseFixture(t, map[string]int{a: 1, b: 2, c3: 3}, true, nil)
	released, err := c.ReleaseGroups(context.Background(), []string{b, a})
	if err != nil || !reflect.DeepEqual(released, []uint32{1, 2}) || !reflect.DeepEqual(*commands, [][]string{{"group", "-d", "1,2"}}) {
		t.Fatalf("release: %v %v %v", released, err, *commands)
	}
	released, err = c.ReleaseGroups(context.Background(), []string{a, b})
	if err != nil || len(released) != 0 || len(*commands) != 1 {
		t.Fatalf("repeated release: %v %v %v", released, err, *commands)
	}
}

func TestRSDReleaseRefusesUnrequestedMembersUnlessReplacing(t *testing.T) {
	c, commands := releaseFixture(t, map[string]int{a: 1, b: 1}, true, nil)
	if _, err := c.ReleaseGroups(context.Background(), []string{a}); !errors.Is(err, system.ErrConflict) || len(*commands) != 0 {
		t.Fatalf("default policy: %v %v", err, *commands)
	}
	c.opts.ReplaceIntersectingGroups = true
	released, err := c.ReleaseGroups(context.Background(), []string{a})
	if err != nil || !reflect.DeepEqual(released, []uint32{1}) {
		t.Fatalf("replacing policy: %v %v", released, err)
	}
}

// A failed command or a readback that still shows a private member is
// indeterminate, and the command is never replayed.
func TestRSDReleaseReportsAnUnverifiedOutcome(t *testing.T) {
	for _, fail := range []error{context.DeadlineExceeded, nil} {
		c, commands := releaseFixture(t, map[string]int{a: 1}, false, fail)
		if _, err := c.ReleaseGroups(context.Background(), []string{a}); !errors.Is(err, system.ErrIndeterminate) || len(*commands) != 1 {
			t.Fatalf("fail=%v: %v %v", fail, err, *commands)
		}
	}
}

func TestRSDReleaseRejectsInvalidTargetsBeforeQuerying(t *testing.T) {
	for _, targets := range [][]string{nil, {a, a}, {"0000:0a:00.0", "0000:0A:00.0"}} {
		c := smiFixture(t)
		c.run = func(context.Context, *exec.Cmd) ([]byte, error) {
			t.Fatal("must not run SMI")
			return nil, nil
		}
		if _, err := c.ReleaseGroups(context.Background(), targets); !errors.Is(err, system.ErrInvalidArgument) {
			t.Fatalf("%v: %v", targets, err)
		}
	}
}

func TestLegacyPCIAttributesKeepSMISpelling(t *testing.T) {
	c := smiFixture(t)
	c.run = func(context.Context, *exec.Cmd) ([]byte, error) {
		return []byte(`{"devices":[{"device":"rbln0","pci":{"dev":"0x1220","bus_id":"0000:AB:00.0","numa_node":"-1","link_speed":"16GT/s","link_width":"x16"}}]}`), nil
	}
	s, err := c.ListDevices(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	d := s.Devices[0]
	if !d.DeviceIDKnown || d.DeviceID != 0x1220 || d.PCIAddress != "0000:ab:00.0" || d.Topology.LinkWidth == nil || *d.Topology.LinkWidth != 16 {
		t.Fatalf("normalized PCI: %+v", d)
	}
	legacy := device.FromSystem(d)
	if legacy.PCIDeviceID != "0x1220" || legacy.PCIBusID != "0000:AB:00.0" || legacy.PCINumaNode != "-1" || legacy.PCILinkSpeed != "16GT/s" || legacy.PCILinkWidth != "x16" {
		t.Fatalf("legacy selector spelling changed: %+v", legacy)
	}
}
