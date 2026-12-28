package control

import "testing"

func TestDirectDNSPatch(t *testing.T) {
	ctrl, done := setupTestControlServer(t)
	defer done()
	const path = "/api/config/apply"
	apply := func(s string) int { return postControl(ctrl, path, []byte(s)).Code }
	if apply(`{"direct_dns_server":"1.1.1.1","direct_dns_ipv4_only":true}`) != 200 {
		t.Fatal("save")
	}
	before := ctrl.cfgMgr.Get()
	if before.DirectMode || before.DirectDNSServer != "1.1.1.1" || !before.DirectDNSIPv4Only {
		t.Fatal("unexpected settings")
	}
	for _, bad := range []string{
		`{"direct_dns_server":null}`,
		`{"direct_dns_server":1}`,
		`{"direct_dns_server":"8.8.8.8","direct_dns_ipv4_only":1}`,
		`{"direct_dns_server":"localhost","direct_mode":true}`,
		`{"direct_dns_server":"127.0.0.1"}`,
		`{"direct_dns_server":"http://8.8.8.8"}`,
		`{"direct_dns_server":"1.1.1.1:1234"}`,
	} {
		if apply(bad) != 400 {
			t.Fatal("accepted", bad)
		}
		c := ctrl.cfgMgr.Get()
		if c.DirectMode || c.DirectDNSServer != before.DirectDNSServer || !c.DirectDNSIPv4Only {
			t.Fatal("partial write", bad)
		}
	}
	if apply(`{"direct_dns_server":""}`) != 200 || ctrl.cfgMgr.Get().DirectDNSIPv4Only || ctrl.cfgMgr.Get().DirectDNSServer != "" {
		t.Fatal("system reset")
	}
}
