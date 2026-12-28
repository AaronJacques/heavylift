package power

import (
	"errors"
	"strings"
	"testing"
)

// winlaptop, 2026-12-01 (read-only): on a Realtek USB Ethernet
// adapter that powercfg arms to wake the computer, with Wake on Magic Packet
// off and Modern Standby as its only sleep, the network off in standby.
var (
	laptopEthernet = WindowsAdapter{Name: "Ethernet", Description: "Realtek Gaming USB 2.5GbE Family Controller"}
	laptopArmed    = "USB4 Root Router (1.0)\r\nUSB4 Root Router (1.0) (001)\r\nRealtek Gaming USB 2.5GbE Family Controller\r\n"
	laptopPower    = WindowsPower{Armed: laptopArmed, ArmedRead: true, MagicPacket: "Disabled", CapsRead: true, ModernStandby: true, StandbyNetwork: 0}
)

// Takt puts a Windows machine to sleep only where it has S3: Modern
// Standby can't be started by a program (winlaptop stayed up when
// asked), so a Modern-Standby-only machine says it can't auto-sleep.
func TestWindowsWake(t *testing.T) {
	ready := laptopPower
	ready.MagicPacket, ready.StandbyNetwork = "Enabled", 1
	s3 := WindowsPower{Armed: laptopArmed, ArmedRead: true, MagicPacket: "Enabled", CapsRead: true, S3: true, StandbyNetwork: -1}
	cases := []struct {
		name    string
		a       WindowsAdapter
		p       WindowsPower
		wake    bool
		why     []string
		fix     []string
		suspend bool
	}{
		{"wifi", WindowsAdapter{Name: "Wi-Fi", Description: "MediaTek Wi-Fi 7 MT7925", Wireless: true}, ready, false, []string{"over Wi-Fi (Wi-Fi)"}, []string{"Ethernet"}, false},
		{"no network", WindowsAdapter{}, ready, false, []string{"isn't connected"}, []string{"Ethernet"}, false},
		{"ultrabook as it is", laptopEthernet, laptopPower, false,
			[]string{"Wake on Magic Packet is off on Ethernet", "Modern Standby with the network off", "needs an administrator"},
			[]string{"Enable-NetAdapterPowerManagement -Name 'Ethernet' -WakeOnMagicPacket", "CONNECTIVITYINSTANDBY 1", "powercfg /setactive SCHEME_CURRENT"}, false},
		{"not armed", laptopEthernet, func() WindowsPower { p := ready; p.Armed = "HID Keyboard Device\r\n"; return p }(), false,
			[]string{"isn't allowed to wake"}, []string{`powercfg /deviceenablewake "Realtek Gaming USB 2.5GbE Family Controller"`}, false},
		{"armed list unreadable", laptopEthernet, func() WindowsPower { p := ready; p.ArmedRead = false; return p }(), false, []string{"didn't say"}, []string{"none known"}, false},
		{"no magic packets", laptopEthernet, func() WindowsPower { p := ready; p.MagicPacket = "Unsupported"; return p }(), false, []string{"can't wake on a magic packet"}, []string{"supports Wake-on-LAN"}, false},
		{"modern standby, network on", laptopEthernet, ready, true, nil, nil, false},
		{"modern standby, managed by Windows", laptopEthernet, func() WindowsPower { p := ready; p.StandbyNetwork = 2; return p }(), true, nil, nil, false},
		{"magic packet setting unreadable", laptopEthernet, func() WindowsPower { p := ready; p.MagicPacket = ""; return p }(), true, nil, nil, false},
		{"S3 desktop", laptopEthernet, s3, true, nil, nil, true},
		{"no sleep state", laptopEthernet, func() WindowsPower { p := s3; p.S3 = false; return p }(), true, nil, nil, false},
		{"sleep states unreadable", laptopEthernet, func() WindowsPower { p := s3; p.CapsRead = false; return p }(), true, nil, nil, false},
	}
	for _, c := range cases {
		info := &Info{}
		WindowsWake(info, c.a, c.p)
		if info.Wakeable != c.wake {
			t.Errorf("%s: wakeable %v: %+v", c.name, info.Wakeable, info)
		}
		for _, w := range c.why {
			if !strings.Contains(info.Reason, w) {
				t.Errorf("%s: reason %q lacks %q", c.name, info.Reason, w)
			}
		}
		for _, f := range c.fix {
			if !strings.Contains(info.Fix, f) {
				t.Errorf("%s: fix %q lacks %q", c.name, info.Fix, f)
			}
		}
		if !c.wake && info.Fix == "" {
			t.Errorf("%s: no fix", c.name)
		}
		if info.CanSuspend != c.suspend {
			t.Errorf("%s: can suspend %v: %+v", c.name, info.CanSuspend, info)
		}
		if !c.suspend && (info.SuspendReason == "" || info.SuspendFix == "" || !strings.Contains(info.WhyNot(), info.SuspendReason)) {
			t.Errorf("%s: no reason or fix for not sleeping: %+v", c.name, info)
		}
		if info.Ready() != (c.wake && c.suspend) {
			t.Errorf("%s: ready %v", c.name, info.Ready())
		}
	}
}

// winlaptop' Ethernet adapter has *WakeOnMagicPacket "0", its Wi-Fi
// card "1"; a driver without the setting says nothing.
func TestRegistryMagicPacket(t *testing.T) {
	if RegistryMagicPacket("0", true) != "Disabled" || RegistryMagicPacket("1", true) != "Enabled" || RegistryMagicPacket("", false) != "" {
		t.Fatal("magic packet setting misread")
	}
}

// With wake on pattern match on, as it is out of the box, any traffic wakes a
// Windows machine that sleeps in S3. That is said with the command that turns
// it off, and stops nothing.
func TestWindowsSaysWhenAnyTrafficWakesIt(t *testing.T) {
	on := WindowsPower{Armed: laptopArmed, ArmedRead: true, MagicPacket: "Enabled", Pattern: "Enabled", CapsRead: true, S3: true, StandbyNetwork: -1}
	named := func(name string) WindowsAdapter { a := laptopEthernet; a.Name = name; return a }
	with := func(change func(*WindowsPower)) WindowsPower { p := on; change(&p); return p }
	for _, c := range []struct {
		what  string
		a     WindowsAdapter
		p     WindowsPower
		ready bool
		says  bool
	}{
		{"on", laptopEthernet, on, true, true},
		{"off", laptopEthernet, with(func(p *WindowsPower) { p.Pattern = "Disabled" }), true, false},
		{"the driver has no such setting", laptopEthernet, with(func(p *WindowsPower) { p.Pattern = "" }), true, false},
		{"Wi-Fi", WindowsAdapter{Name: "Wi-Fi", Description: laptopEthernet.Description, Wireless: true}, on, false, false},
		{"Modern Standby", laptopEthernet, with(func(p *WindowsPower) { p.S3, p.ModernStandby, p.IdleSleepSec = false, true, 1800 }), true, false},
		{"it may wake nothing", laptopEthernet, with(func(p *WindowsPower) { p.Armed = "" }), false, false},
		{"an apostrophe", named("Dev's LAN"), on, true, true},
	} {
		info := &Info{}
		WindowsWake(info, c.a, c.p)
		if info.Ready() != c.ready {
			t.Errorf("%s: ready %v, want %v: %+v", c.what, info.Ready(), c.ready, info)
		}
		if !c.says {
			if info.TrafficWakes != "" || info.TrafficFix != "" {
				t.Errorf("%s: says %q, fix %q", c.what, info.TrafficWakes, info.TrafficFix)
			}
			continue
		}
		if want := "any network traffic can wake it (wake on pattern match is on for " + c.a.Name + "), "; !strings.HasPrefix(info.TrafficWakes, want) {
			t.Errorf("%s: says %q, want %q", c.what, info.TrafficWakes, want)
		}
		if want := "Set-NetAdapterPowerManagement -Name '" + strings.ReplaceAll(c.a.Name, "'", "''") + "' -WakeOnPattern Disabled "; !strings.HasPrefix(info.TrafficFix, want) {
			t.Errorf("%s: fix %q, want %q", c.what, info.TrafficFix, want)
		}
	}
}

// A PC with two adapters, seen: the setting is off on the one Takt wakes it
// through and on for the other, whose traffic is no concern of Takt's.
func TestOnlyTheAdapterTaktWakesThroughCounts(t *testing.T) {
	const wakes, other = "{11111111-AAAA-4000-8000-000000000001}", "{11111111-AAAA-4000-8000-000000000002}"
	class := map[string]map[string]string{
		"0000": {"NetCfgInstanceId": wakes, "*WakeOnPattern": "0", "*WakeOnMagicPacket": "1"},
		"0001": {}, // a filter driver's: neither an id nor settings
		"0002": {"NetCfgInstanceId": other, "*WakeOnPattern": "1", "*WakeOnMagicPacket": "1"},
		"0003": {"NetCfgInstanceId": "{11111111-AAAA-4000-8000-000000000003}"},
	}
	read := func(key, name string) (string, error) {
		if v, ok := class[key][name]; ok {
			return v, nil
		}
		return "", errors.New("no such value")
	}
	for _, order := range [][]string{{"0000", "0001", "0002", "0003"}, {"0003", "0002", "0001", "0000"}} {
		for guid, says := range map[string]bool{wakes: false, strings.ToLower(wakes): false, other: true, class["0003"]["NetCfgInstanceId"]: false, "": false} {
			p := WindowsPower{Armed: laptopArmed, ArmedRead: true, CapsRead: true, S3: true}
			p.MagicPacket = RegistryMagicPacket(adapterSetting(order, guid, "*WakeOnMagicPacket", read))
			p.Pattern = RegistryMagicPacket(adapterSetting(order, guid, "*WakeOnPattern", read))
			info := &Info{}
			WindowsWake(info, laptopEthernet, p)
			if !info.Ready() || (info.TrafficWakes != "") != says {
				t.Errorf("%s in %v: ready %v, says %q, want a note %v", guid, order, info.Ready(), info.TrafficWakes, says)
			}
		}
	}
}

// A Modern-Standby-only machine sleeps by Windows' own idle timer: Takt
// can auto-sleep it when that timer is set, and says to set it when it is
// "never" (or couldn't be read).
func TestModernStandbySleepsByItsOwnTimer(t *testing.T) {
	p := laptopPower
	p.MagicPacket, p.StandbyNetwork = "Enabled", 1 // with the fixes applied

	p.IdleSleepSec = 1800
	info := &Info{}
	WindowsWake(info, laptopEthernet, p)
	if !info.Ready() || !info.SleepsItself || info.IdleSleepMin != 30 {
		t.Fatalf("%+v", info)
	}

	for sec, want := range map[int]string{0: "set to never when plugged in", -1: "couldn't read that timer"} {
		p.IdleSleepSec = sec
		info := &Info{}
		WindowsWake(info, laptopEthernet, p)
		if !info.Wakeable || info.CanSuspend || info.SleepsItself || info.Ready() {
			t.Fatalf("%d: %+v", sec, info)
		}
		why := info.WhyNot()
		for _, w := range []string{"only sleep is Modern Standby", "ERROR_NOT_SUPPORTED", want} {
			if !strings.Contains(why, w) {
				t.Errorf("%d: why not %q lacks %q", sec, why, w)
			}
		}
		if sec == 0 && !strings.Contains(info.SuspendFix, "Make my device sleep after") {
			t.Errorf("fix %q", info.SuspendFix)
		}
	}
}
