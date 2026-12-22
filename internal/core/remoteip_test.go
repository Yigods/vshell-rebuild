package core

import (
	"net"
	"testing"
)

func TestRemoteIPOf(t *testing.T) {
	cases := []struct {
		name string
		addr net.Addr
		want string
	}{
		{"tcp", &net.TCPAddr{IP: net.ParseIP("127.0.0.1"), Port: 1234}, "127.0.0.1"},
		{"udp", &net.UDPAddr{IP: net.ParseIP("10.1.2.3"), Port: 53}, "10.1.2.3"},
		{"string-hostport", ossStrAddr("192.0.2.7:4567"), "192.0.2.7"},
		{"string-ipv6", ossStrAddr("[2001:db8::1]:80"), "2001:db8::1"},
		{"dns-sid", dnsVirtualAddr("895bd522f824ac8a"), "895bd522f824ac8a"},
		{"raw-no-port", ossStrAddr("nodash"), "nodash"},
		{"nil", nil, ""},
	}
	for _, c := range cases {
		if got := remoteIPOf(c.addr); got != c.want {
			t.Errorf("%s: got %q want %q", c.name, got, c.want)
		}
	}
}
