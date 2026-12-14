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
	"slices"
	"time"

	"github.com/soypat/lneto"
	"github.com/soypat/lneto/x/xnet"
)

// Compile time check to ensure LnetoStack implements DHCPStack interface.
var _ DHCPStack = (*LnetoStack)(nil)

// lneto DHCP client timing parameters.
const (
	// lnetoDHCPAttempt is the timeout of each DISCOVER/REQUEST exchange.
	lnetoDHCPAttempt = 4 * time.Second
	// lnetoDHCPMaxInterval caps the exponential interval between
	// exchanges (RFC 2131, 4.1).
	lnetoDHCPMaxInterval = 64 * time.Second
	// lnetoDHCPPoll is the polling interval of blocking lneto operations,
	// xnet caps those to 1000 polls so it must exceed 1/1000 of the
	// operation timeout.
	lnetoDHCPPoll = 5 * time.Millisecond

	// lnetoARPTimeout and lnetoARPRetries control gateway resolution.
	lnetoARPTimeout = 2 * time.Second
	lnetoARPRetries = 3
)

var errLeaseExpired = errors.New("dhcp: lease expired")

var lnetoBroadcastMAC = [6]byte{0xff, 0xff, 0xff, 0xff, 0xff, 0xff}

// DHCP implements [DHCPStack] for the lneto stack, using its DHCPv4 client.
//
// The stack must be configured (see [LnetoStack.Configure]), the DHCP host
// name and client identifier are those of the lneto stack configuration
// (see [LnetoConfig.Hostname]), [DHCPConfig.Hostname] and
// [DHCPConfig.ClientID] are ignored. On lease acquisition the stack address,
// subnet, DNS server and gateway are replaced with the leased ones.
//
// While the initial lease is being acquired, any existing (e.g. static)
// address is cleared during each exchange (see [LnetoStack.dhcpAcquire]).
//
// The lneto client does not implement the RENEWING and REBINDING states,
// therefore the lease is renewed by a new exchange (requesting the leased
// address) from the renewal time onwards, until the context is done or the
// lease expires, at which point the leased address is removed (and, on
// expiration, a new lease is acquired).
//
// Only one DHCP client can run on the stack at a time.
func (ls *LnetoStack) DHCP(ctx context.Context, cfg *DHCPConfig) (lease *DHCPLease, err error) {
	if ls.stack.HardwareAddr() == [6]byte{} {
		return nil, errors.New("stack not configured")
	}

	if !ls.dhcpActive.CompareAndSwap(false, true) {
		return nil, errors.New("dhcp: client already running")
	}

	if cfg == nil {
		cfg = &DHCPConfig{}
	}

	if lease, err = ls.dhcpAcquire(ctx, [4]byte{}, time.Time{}, true); err != nil {
		ls.dhcpActive.Store(false)
		return
	}

	if err = ls.applyLease(ctx, lease); err != nil {
		ls.dhcpActive.Store(false)
		return nil, err
	}

	if cfg.OnLease != nil {
		cfg.OnLease(lease)
	}

	go ls.dhcpMaintain(ctx, cfg, lease, time.Now())

	return
}

func (ls *LnetoStack) dhcpMaintain(ctx context.Context, cfg *DHCPConfig, lease *DHCPLease, acquired time.Time) {
	defer ls.dhcpActive.Store(false)

	held := true

	lost := func() {
		if !held {
			return
		}

		ls.removeLease()
		held = false

		if cfg.OnLease != nil {
			cfg.OnLease(nil)
		}
	}

	defer lost()

	for {
		var renewal <-chan time.Time
		var timer *time.Timer

		// a zero lease time is treated as infinite
		if lease.LeaseTime > 0 {
			timer = time.NewTimer(time.Until(acquired.Add(lease.RenewalTime)))
			renewal = timer.C
		}

		select {
		case <-ctx.Done():
			if timer != nil {
				timer.Stop()
			}
			return
		case <-renewal:
		}

		expiration := acquired.Add(lease.LeaseTime)
		renewed, err := ls.dhcpAcquire(ctx, lease.Address.Addr().As4(), expiration, false)

		if errors.Is(err, errLeaseExpired) {
			log.Printf("dhcp: lease %v expired, acquiring a new one", lease.Address)
			lost()

			renewed, err = ls.dhcpAcquire(ctx, [4]byte{}, time.Time{}, true)
		}

		if err != nil {
			// context done
			return
		}

		if err = ls.applyLease(ctx, renewed); err != nil {
			log.Printf("dhcp: could not apply lease %v, %v", renewed.Address, err)
		}

		held = true

		if cfg.OnLease != nil {
			cfg.OnLease(renewed)
		}

		lease = renewed
		acquired = time.Now()
	}
}

func dhcpPoll(ctx context.Context) lneto.BackoffStrategy {
	timer := time.NewTimer(lnetoDHCPPoll)
	timer.Stop()

	return func(uint) time.Duration {
		if ctx.Err() == nil {
			timer.Reset(lnetoDHCPPoll)

			select {
			case <-ctx.Done():
				timer.Stop()
			case <-timer.C:
			}
		}

		return lneto.BackoffFlagNop
	}
}

func (ls *LnetoStack) dhcpAcquire(ctx context.Context, reqAddr [4]byte, until time.Time, initial bool) (lease *DHCPLease, err error) {
	blocking := ls.stack.StackBlocking(dhcpPoll(ctx))
	interval := lnetoDHCPAttempt

	for {
		if !until.IsZero() && !time.Now().Before(until) {
			return nil, errLeaseExpired
		}

		start := time.Now()
		res, err := ls.dhcpExchange(blocking, reqAddr, initial)

		if err = errors.Join(ctx.Err(), err); err == nil {
			return lnetoLease(res), nil
		}

		if ctx.Err() != nil {
			return nil, ctx.Err()
		}

		// wait for the remainder of the current interval
		wait := time.NewTimer(interval - time.Since(start))

		select {
		case <-ctx.Done():
			wait.Stop()
			return nil, ctx.Err()
		case <-wait.C:
		}

		interval = min(2*interval, lnetoDHCPMaxInterval)
	}
}

func (ls *LnetoStack) dhcpExchange(blocking xnet.StackBlocking, reqAddr [4]byte, initial bool) (*xnet.DHCPResults, error) {
	if addr := ls.stack.Addr4(); initial && addr != [4]byte{} {
		ls.stack.SetAddr4([4]byte{})
		defer ls.stack.SetAddr4(addr)
	}

	// lneto sends DHCP messages to the gateway hardware address, which
	// defaults to broadcast, it must be restored to broadcast during the
	// exchange to reach DHCP servers other than the gateway (connections
	// are not affected as they retain their own hardware address).
	if gw := ls.stack.GatewayHardwareAddr(); gw != lnetoBroadcastMAC {
		ls.stack.SetGatewayHardwareAddr(lnetoBroadcastMAC)
		defer ls.stack.SetGatewayHardwareAddr(gw)
	}

	return blocking.DoDHCPv4(reqAddr, lnetoDHCPAttempt)
}

func (ls *LnetoStack) applyLease(ctx context.Context, lease *DHCPLease) (err error) {
	res := &xnet.DHCPResults{
		AssignedAddr4: lease.Address.Addr().As4(),
		Subnet:        lease.Address,
		DNSServers:    lease.DNS,
	}

	if err = ls.stack.AssimilateDHCPResults(res); err != nil {
		return
	}

	if !lease.Gateway.IsValid() {
		ls.stack.SetGatewayHardwareAddr(lnetoBroadcastMAC)
		return
	}

	// gateway resolution failures are not fatal as they might be transient
	retrying := ls.stack.StackRetrying(dhcpPoll(ctx))

	if hw, err := retrying.DoResolveHardwareAddress6(lease.Gateway, lnetoARPTimeout, lnetoARPRetries); err != nil {
		log.Printf("dhcp: could not resolve gateway %v, %v", lease.Gateway, err)
	} else {
		ls.stack.SetGatewayHardwareAddr(hw)
	}

	return nil
}

func (ls *LnetoStack) removeLease() {
	ls.stack.SetAddr4([4]byte{})
	ls.stack.SetSubnet4([4]byte{}, 0)
	ls.stack.SetGatewayHardwareAddr(lnetoBroadcastMAC)
}

func lnetoLease(res *xnet.DHCPResults) (lease *DHCPLease) {
	bits := res.Subnet.Bits()

	// a missing (or zero) subnet mask results in a host route
	if bits <= 0 {
		bits = 32
	}

	lease = &DHCPLease{
		Address:       netip.PrefixFrom(netip.AddrFrom4(res.AssignedAddr4), bits),
		Gateway:       res.Router,
		Server:        res.ServerAddr,
		LeaseTime:     time.Duration(res.TLease) * time.Second,
		RenewalTime:   time.Duration(res.TRenewal) * time.Second,
		RebindingTime: time.Duration(res.TRebind) * time.Second,
	}

	// results are reused by lneto, copy DNS servers
	for _, dns := range slices.Clone(res.DNSServers) {
		if dns.Is4() {
			lease.DNS = append(lease.DNS, dns)
		}
	}

	// RFC 2131, 4.4.5: default T1 and T2 when not provided
	if lease.RenewalTime == 0 {
		lease.RenewalTime = lease.LeaseTime / 2
	}

	if lease.RebindingTime == 0 {
		lease.RebindingTime = lease.LeaseTime * 7 / 8
	}

	return
}
