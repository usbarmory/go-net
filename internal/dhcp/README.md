# Provenance

This directory contains the DHCPv4 client from the [Fuchsia netstack DHCP
package](https://pkg.go.dev/go.fuchsia.dev/fuchsia/src/connectivity/network/netstack/dhcp)
as imported, and adapted to recent gVisor APIs, by the [Armored Witness
project](https://github.com/transparency-dev/armored-witness-applet/tree/488ede8/third_party/dhcp).

Only the DHCP client support has been imported and changes have been made to
adapt it to [go-net](https://github.com/usbarmory/go-net).
