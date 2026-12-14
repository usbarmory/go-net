// Copyright (c) The go-net authors. All Rights Reserved.
//
// Use of this source code is governed by the license
// that can be found in the LICENSE file.

// Package gnet implements TCP/IP connectivity through a generic
// [NetworkDevice] interface and TCP/IP [Stack].
//
// The package provides [GVisorStack] as pure Go [Stack] implementation using
// gVisor.
//
// This package is designed for, but not limited to, use with `GOOS=tamago` as
// supported by the TamaGo framework for bare metal Go, see
// https://github.com/usbarmory/tamago.
package gnet

import (
	"context"
	"crypto/rand"
	"errors"
	"net"
	"net/netip"
	"runtime"
	"time"
)

const (
	// MTU represents the Maximum Transmission Unit.
	MTU = 1500

	// EthernetMinimumSize is the minimum size of a valid ethernet frame.
	EthernetMinimumSize = 14

	// EthernetMaximumSize is the maximum size of a valid ethernet frame.
	EthernetMaximumSize = 18
)

// NetworkDevice represents a generic network device interface capable of
// receiving and transmitting raw Ethernet frames.
type NetworkDevice interface {
	// Receive receives a single Ethernet frame from a network adapter.
	Receive(buf []byte) (n int, err error)
	// Transmit transmits a single Ethernet frame to a network adapter.
	Transmit(buf []byte) (err error)
}

// Stack is the interface for a network stack implementation.
// It manages a single NIC and provides socket-level networking.
type Stack interface {
	// Configure sets the NIC ID, MAC address, IP prefix and gateway.
	// Gateway may be invalid.
	Configure(mac net.HardwareAddr, ip netip.Prefix, gw netip.Addr) error
	// HardwareAddress returns the MAC address of the NIC.
	HardwareAddress() (net.HardwareAddr, error)
	// EnableICMP registers an ICMP handler on the stack.
	EnableICMP() error
	// Socket creates a network socket bound to laddr and connected to raddr.
	Socket(ctx context.Context, network string, family, sotype int, laddr, raddr net.Addr) (c interface{}, err error)
	// SetWriteNotify registers a callback invoked when outbound data is ready.
	// The argument buffer if present can be used by the callback to fulfill data exchange.
	SetWriteNotify(cb func(auxbuf []byte))
	// WriteOutboundPacket dequeues one outbound packet into buf, returning bytes written.
	WriteOutboundPacket(buf []byte) (int, error)
	// RecvInboundPacket delivers an inbound packet to the stack.
	RecvInboundPacket(buf []byte) error
}

// DHCPConfig represents optional DHCPv4 client parameters.
type DHCPConfig struct {
	// Hostname is sent to the server as Host Name option (12), not
	// supported by [LnetoStack] (see [LnetoConfig.Hostname]).
	Hostname string
	// ClientID is sent to the server as Client Identifier option (61), not
	// supported by [LnetoStack].
	ClientID string
	// OnLease is an optional function invoked on every lease acquisition,
	// renewal included, and with a nil lease when the lease is lost (on
	// expiration or termination).
	OnLease func(lease *DHCPLease)
}

// DHCPLease represents the network configuration obtained from a DHCPv4
// server.
type DHCPLease struct {
	// Address is the leased IPv4 address and subnet.
	Address netip.Prefix
	// Gateway is the default router, it may be invalid.
	Gateway netip.Addr
	// DNS lists the DNS servers, if any.
	DNS []netip.Addr
	// Server is the address of the DHCP server which granted the lease.
	Server netip.Addr

	// LeaseTime is the address lease duration.
	LeaseTime time.Duration
	// RenewalTime is the duration (T1) after which the lease should be
	// renewed.
	RenewalTime time.Duration
	// RebindingTime is the duration (T2) after which the lease should be
	// rebound.
	RebindingTime time.Duration
}

// DHCPStack is implemented by [Stack] implementations which support IPv4
// address configuration through DHCP.
type DHCPStack interface {
	// DHCP obtains an IPv4 lease, configures the stack with it and returns
	// it, the argument configuration is optional. The lease is renewed in
	// the background until the context is done, at which point the leased
	// address is removed.
	DHCP(ctx context.Context, cfg *DHCPConfig) (*DHCPLease, error)
}

// Interface bridges a [Stack] and a [NetworkDevice], driving packet I/O
// between them.
type Interface struct {
	// Stack represents a [Stack] instance.
	Stack Stack
	// HandleStackErr defines an optional function to handle [Stack]
	// errors.
	HandleStackErr func(err error, tx bool)

	// NetworkDevice represents a [NetworkDevice] instance.
	NetworkDevice NetworkDevice

	txBuf []byte
}

// Init initializes an [Interface] bridging its [Stack] and [NetworkDevice].
//
// If [Stack] is not set a default implementation is initialized, the stack is
// configured with the CIDR address and hardware (MAC) address.
//
// If [NetworkDevice] is not set the [Stack] is left without a transmission
// callback and [Interface.Start] has no effect.
//
// The gateway may or may not be provided, an empty MAC will result in a random
// [Stack.HardwareAddress].
//
// An empty CIDR address leaves the [Stack] unaddressed, for later
// configuration through [Interface.DHCP].
func (iface *Interface) Init(addr string, mac string, gateway string) (err error) {
	var laddr net.HardwareAddr
	var pfx netip.Prefix

	if len(addr) > 0 {
		if pfx, err = netip.ParsePrefix(addr); err != nil {
			return err
		}
	}

	if len(mac) == 0 {
		laddr = make([]byte, 6)
		rand.Read(laddr)
		// flag address as unicast and locally administered
		laddr[0] &= 0xfe
		laddr[0] |= 0x02
	} else {
		if laddr, err = net.ParseMAC(mac); err != nil {
			return err
		}
	}

	if iface.Stack == nil {
		iface.Stack = NewGVisorStack(1)
	}

	gwaddr, _ := netip.ParseAddr(gateway)

	if err = iface.Stack.Configure(laddr, pfx, gwaddr); err != nil {
		return err
	}

	if iface.NetworkDevice != nil {
		iface.Stack.SetWriteNotify(iface.notifyTx)
	}

	return
}

// DHCP obtains an IPv4 address lease through DHCP and configures the [Stack]
// with it, the [Stack] must implement [DHCPStack].
//
// Packet reception must be running (see [Interface.Start]) for the exchange
// to complete. The function returns the first lease, retrying until one is
// obtained or the context is done.
//
// The lease is renewed in the background for as long as the context is not
// done, [DHCPConfig.OnLease] can be used to track lease changes. The context
// must therefore outlive the use of the leased address, which is removed once
// the context is done.
func (iface *Interface) DHCP(ctx context.Context, cfg *DHCPConfig) (*DHCPLease, error) {
	s, ok := iface.Stack.(DHCPStack)

	if !ok {
		return nil, errors.New("stack does not support DHCP")
	}

	return s.DHCP(ctx, cfg)
}

// Start begins processing of incoming packets, the function receives packets
// through [NetworkDevice.Receive] and handles them through
// [Stack.RecvInboundPacket], it should never return.
func (iface *Interface) Start(ctx context.Context) error {
	buf := make([]byte, MTU+EthernetMaximumSize)

	if iface.NetworkDevice == nil {
		return errors.New("nil network device")
	}

	for ctx.Err() == nil {
		n, err := iface.rx(buf)

		if err != nil || n == 0 {
			runtime.Gosched()
		}
	}

	return ctx.Err()
}

// Flush transmits all outbound packets queued by the [Stack] through
// [NetworkDevice.Transmit], it returns the number of packets dequeued.
func (iface *Interface) Flush() (n int, err error) {
	if iface.NetworkDevice == nil {
		return 0, errors.New("nil network device")
	}

	if iface.txBuf == nil {
		iface.txBuf = make([]byte, MTU+EthernetMaximumSize)
	}

	for {
		m, err := iface.Stack.WriteOutboundPacket(iface.txBuf)

		if err != nil && iface.HandleStackErr != nil {
			iface.HandleStackErr(err, true)
		}

		if err != nil || m == 0 {
			return n, err
		}

		n++

		if m < EthernetMinimumSize {
			continue
		}

		if err = iface.NetworkDevice.Transmit(iface.txBuf[:m]); err != nil {
			return n, err
		}
	}
}

func (iface *Interface) tx(buf []byte) (n int, err error) {
	if n, err = iface.Stack.WriteOutboundPacket(buf); err != nil {
		if iface.HandleStackErr != nil {
			iface.HandleStackErr(err, true)
		}

		return
	}

	if n < EthernetMinimumSize {
		return 0, nil
	}

	return n, iface.NetworkDevice.Transmit(buf[:n])
}

func (iface *Interface) rx(buf []byte) (n int, err error) {
	n, err = iface.NetworkDevice.Receive(buf)

	if n == 0 || err != nil {
		return
	}

	if err = iface.Stack.RecvInboundPacket(buf[:n]); err != nil {
		if iface.HandleStackErr != nil {
			iface.HandleStackErr(err, false)
		}
	}

	return
}

func (iface *Interface) notifyTx(buf []byte) {
	if len(buf) == 0 {
		buf = make([]byte, MTU+EthernetMaximumSize)
	}

	iface.tx(buf)
}
