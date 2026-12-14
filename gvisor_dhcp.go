// Copyright (c) The go-net authors. All Rights Reserved.
//
// Use of this source code is governed by the license
// that can be found in the LICENSE file.

package gnet

import (
	"context"
	"errors"
	"log"
	"net/netip"
	"time"

	"gvisor.dev/gvisor/pkg/tcpip"
	"gvisor.dev/gvisor/pkg/tcpip/header"

	"github.com/usbarmory/go-net/internal/dhcp"
)

// Compile time check to ensure GVisorStack implements DHCPStack interface.
var _ DHCPStack = (*GVisorStack)(nil)

// DHCP client timing parameters.
const (
	// dhcpAcquisition is the timeout of each acquisition attempt.
	dhcpAcquisition = 60 * time.Second

	// dhcpBackoff is the delay between failed acquisition attempts.
	dhcpBackoff = 1 * time.Second

	// dhcpRetransmission is the initial retransmission timeout, doubled up
	// to 64 seconds (RFC 2131, 4.1).
	dhcpRetransmission = 4 * time.Second
)

// DHCP implements [DHCPStack] for the gVisor stack, the DHCPv4 protocol is
// handled by a DHCP client derived from the Fuchsia netstack one (see
// internal/dhcp).
//
// The stack must be configured (see [GVisorStack.Configure]), on lease
// acquisition all existing NIC IPv4 addresses and routes are replaced with
// the leased address, its subnet route and a default route through the leased
// gateway. An existing address identical to the leased one is preserved,
// along with its connections.
//
// The lease is renewed (and, if needed, rebound or acquired again) in the
// background until the context is done, at which point (or on lease
// expiration) the leased address and its routes are removed.
func (g *GVisorStack) DHCP(ctx context.Context, cfg *DHCPConfig) (lease *DHCPLease, err error) {
	if g.Stack == nil || g.Link == nil {
		return nil, errors.New("stack not configured")
	}

	if cfg == nil {
		cfg = &DHCPConfig{}
	}

	first := make(chan *DHCPLease, 1)

	acquired := func(oldAddr, newAddr tcpip.AddressWithPrefix, c dhcp.Config) {
		var lease *DHCPLease

		if newAddr.Address.BitLen() == 0 {
			// lease expired or client terminated
			g.removeLease(oldAddr)
		} else {
			lease = dhcpLease(newAddr, c)

			if err := g.setAddress(lease.Address, lease.Gateway); err != nil {
				log.Printf("dhcp: could not apply lease %v, %v", lease.Address, err)
				return
			}

			select {
			case first <- lease:
			default:
			}
		}

		if cfg.OnLease != nil {
			cfg.OnLease(lease)
		}
	}

	client := dhcp.NewClient(g.Stack, g.NICID, g.Link.LinkAddress(), cfg.ClientID, cfg.Hostname,
		dhcpAcquisition, dhcpBackoff, dhcpRetransmission, acquired)

	done := make(chan struct{})

	go func() {
		client.Run(ctx)
		close(done)
	}()

	select {
	case lease = <-first:
		return lease, nil
	case <-ctx.Done():
		// wait for the client to restore the NIC
		<-done
		return nil, ctx.Err()
	}
}

func (g *GVisorStack) removeLease(addr tcpip.AddressWithPrefix) {
	if addr.Address.BitLen() == 0 {
		return
	}

	g.Stack.RemoveAddress(g.NICID, addr.Address)

	var rt []tcpip.Route

	for _, r := range g.Stack.GetRouteTable() {
		if r.NIC != g.NICID || r.Destination.ID().BitLen() != header.IPv4AddressSizeBits {
			rt = append(rt, r)
		}
	}

	g.Stack.SetRouteTable(rt)
}

func dhcpLease(addr tcpip.AddressWithPrefix, c dhcp.Config) (lease *DHCPLease) {
	lease = &DHCPLease{
		Address:       netip.PrefixFrom(netip.AddrFrom4(addr.Address.As4()), addr.PrefixLen),
		LeaseTime:     c.LeaseLength.Duration(),
		RenewalTime:   c.RenewTime.Duration(),
		RebindingTime: c.RebindTime.Duration(),
	}

	if c.ServerAddress.BitLen() == header.IPv4AddressSizeBits {
		lease.Server = netip.AddrFrom4(c.ServerAddress.As4())
	}

	for _, r := range c.Router {
		if r.BitLen() == header.IPv4AddressSizeBits {
			lease.Gateway = netip.AddrFrom4(r.As4())
			break
		}
	}

	for _, d := range c.DNS {
		if d.BitLen() == header.IPv4AddressSizeBits {
			lease.DNS = append(lease.DNS, netip.AddrFrom4(d.As4()))
		}
	}

	return
}
