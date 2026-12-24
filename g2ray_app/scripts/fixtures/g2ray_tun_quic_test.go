package tun

import (
	"context"
	"testing"
	"time"

	"github.com/xtls/xray-core/common/buf"
	xnet "github.com/xtls/xray-core/common/net"
	"github.com/xtls/xray-core/common/platform"
	"github.com/xtls/xray-core/transport"
	"gvisor.dev/gvisor/pkg/buffer"
	"gvisor.dev/gvisor/pkg/tcpip"
	"gvisor.dev/gvisor/pkg/tcpip/checksum"
	"gvisor.dev/gvisor/pkg/tcpip/header"
	"gvisor.dev/gvisor/pkg/tcpip/link/channel"
	"gvisor.dev/gvisor/pkg/tcpip/stack"
)

type quicTestTun struct{ *channel.Endpoint }

func (quicTestTun) Start() error                               { return nil }
func (quicTestTun) Close() error                               { return nil }
func (quicTestTun) Name() (string, error)                      { return "test", nil }
func (quicTestTun) Index() (int, error)                        { return 1, nil }
func (t quicTestTun) newEndpoint() (stack.LinkEndpoint, error) { return t.Endpoint, nil }

type quicTestDispatcher struct {
	testDispatcher
	seen chan xnet.Destination
}

func (d *quicTestDispatcher) DispatchLink(_ context.Context, dest xnet.Destination, link *transport.Link) error {
	mb, _ := link.Reader.ReadMultiBuffer()
	buf.ReleaseMulti(mb)
	d.seen <- dest
	return nil
}

func udpTestPacket(port uint16) *stack.PacketBuffer {
	src, dst := tcpip.AddrFrom4([4]byte{10, 0, 0, 2}), tcpip.AddrFrom4([4]byte{142, 250, 1, 1})
	payload := []byte("quic initial")
	packet := make([]byte, header.IPv4MinimumSize+header.UDPMinimumSize+len(payload))
	ip := header.IPv4(packet)
	ip.Encode(&header.IPv4Fields{TotalLength: uint16(len(packet)), TTL: 64,
		Protocol: uint8(header.UDPProtocolNumber), SrcAddr: src, DstAddr: dst})
	ip.SetChecksum(^ip.CalculateChecksum())
	u := header.UDP(ip.Payload())
	u.Encode(&header.UDPFields{SrcPort: 40000, DstPort: port, Length: uint16(len(u))})
	copy(u.Payload(), payload)
	sum := header.PseudoHeaderChecksum(header.UDPProtocolNumber, src, dst, uint16(len(u)))
	u.SetChecksum(^u.CalculateChecksum(checksum.Checksum(payload, sum)))
	return stack.NewPacketBuffer(stack.PacketBufferOptions{Payload: buffer.MakeWithData(packet)})
}

func TestG2RayTunRejectsBlockedQUICAtOnce(t *testing.T) {
	for _, test := range []struct {
		name, flag string
		port       uint16
		rejected   bool
	}{{"blocked QUIC", "1", 443, true}, {"other UDP", "1", 53, false}, {"QUIC allowed", "0", 443, false}} {
		t.Run(test.name, func(t *testing.T) {
			t.Setenv(platform.TunRejectQUICKey, test.flag)
			endpoint := channel.New(16, 1500, "")
			dispatcher := &quicTestDispatcher{seen: make(chan xnet.Destination, 1)}
			handler := &Handler{ctx: context.Background(), config: &Config{}, dispatcher: dispatcher}
			s, err := NewStack(context.Background(), StackOptions{Tun: quicTestTun{endpoint}, IdleTimeout: time.Minute}, handler)
			if err != nil {
				t.Fatal(err)
			}
			if err := s.Start(); err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			endpoint.InjectInbound(header.IPv4ProtocolNumber, udpTestPacket(test.port))
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			if !test.rejected {
				select {
				case dest := <-dispatcher.seen:
					if dest.Port != xnet.Port(test.port) {
						t.Fatalf("dispatched to %v", dest)
					}
				case <-ctx.Done():
					t.Fatal("allowed UDP was not dispatched")
				}
				return
			}
			reply := endpoint.ReadContext(ctx)
			if reply == nil {
				t.Fatal("no ICMP answer for blocked QUIC")
			}
			defer reply.DecRef()
			ip := header.IPv4(reply.ToView().AsSlice())
			icmp := header.ICMPv4(ip.Payload())
			if ip.TransportProtocol() != header.ICMPv4ProtocolNumber || icmp.Type() != header.ICMPv4DstUnreachable ||
				icmp.Code() != header.ICMPv4PortUnreachable || ip.DestinationAddress() != tcpip.AddrFrom4([4]byte{10, 0, 0, 2}) {
				t.Fatalf("unexpected answer: protocol %d type %d code %d", ip.TransportProtocol(), icmp.Type(), icmp.Code())
			}
			select {
			case dest := <-dispatcher.seen:
				t.Fatalf("rejected QUIC was also dispatched to %v", dest)
			default:
			}
		})
	}
}
