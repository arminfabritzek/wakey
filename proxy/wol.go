package main

import (
	"bytes"
	"fmt"
	"net"
	"net/netip"
)

// WOLSender sends one Wake-on-LAN magic packet. It is an interface so the
// tests can count wake attempts without ever putting a packet on a network.
type WOLSender interface {
	Send(mac net.HardwareAddr) error
}

// MagicPacket returns the 102-byte Wake-on-LAN payload:
// 6 bytes of 0xFF followed by the MAC address repeated 16 times.
func MagicPacket(mac net.HardwareAddr) ([]byte, error) {
	if len(mac) != 6 {
		return nil, fmt.Errorf("magic packet needs a 6-byte MAC, got %d bytes", len(mac))
	}
	pkt := bytes.Repeat([]byte{0xFF}, 6)
	for range 16 {
		pkt = append(pkt, mac...)
	}
	return pkt, nil
}

// UDPBroadcastSender sends magic packets as UDP datagrams to a (directed)
// broadcast address. Go enables SO_BROADCAST on UDP sockets by default.
type UDPBroadcastSender struct {
	Addr netip.AddrPort
}

func (s UDPBroadcastSender) Send(mac net.HardwareAddr) error {
	pkt, err := MagicPacket(mac)
	if err != nil {
		return err
	}
	conn, err := net.DialUDP("udp4", nil, net.UDPAddrFromAddrPort(s.Addr))
	if err != nil {
		return err
	}
	defer conn.Close()
	_, err = conn.Write(pkt)
	return err
}
