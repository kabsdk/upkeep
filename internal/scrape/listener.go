package scrape

import (
	"bytes"
	"encoding/binary"
	"errors"
	"net"
	"net/netip"

	"golang.org/x/sys/unix"
)

// inetDiagID, inetDiagReq and inetDiagMsg are the kernel's inet_diag_sockid, inet_diag_req_v2 and inet_diag_msg.
type inetDiagID struct {
	Port, ToPort [2]byte // the ports and the addresses are in network order
	IP, To       [16]byte
	Device       uint32
	Cookie       uint64
}

type inetDiagReq struct {
	Family, Protocol, Ext, _ uint8
	States                   uint32
	ID                       inetDiagID
}

type inetDiagMsg struct {
	Family, State, Timer, Retrans uint8
	ID                            inetDiagID
	Expires, RQueue, WQueue, UID  uint32
	Inode                         uint32
}

const tcpListen = 10 // TCP_LISTEN

// listener gives the inode of the socket that listens at an address, or 0 if none does. protocol is TCP, but for a test. device is
// what the socket is bound to, if anything. It asks for the one socket, as a list, such as /proc/net/tcp, comes in pieces:
// whoever opens and closes sockets meanwhile can make it leave out another one. The kernel can also miss the one, rarely, while
// somebody moves others in the same chain of its table. So only a socket that it finds is certain, and else it is asked again.
func listener(protocol uint8, at netip.AddrPort, device string) (uint32, error) {
	index := 0
	if device != "" {
		i, err := net.InterfaceByName(device)
		if err != nil {
			return 0, err
		}
		index = i.Index
	}
	for range 10 {
		inode, err := ask(protocol, at, index)
		if !errors.Is(err, unix.ENOENT) {
			return inode, err
		}
	}
	// It also says that when it cannot answer at all. So ask for one that is there.
	l, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		return 0, err
	}
	defer l.Close()
	_, err = ask(protocol, l.Addr().(*net.TCPAddr).AddrPort(), 0)
	if errors.Is(err, unix.ENOENT) {
		err = errors.New("it has no tcp_diag, or cannot load it")
	}
	return 0, err
}

// ask is listener's question. Its error is ENOENT if the kernel knows of none, or cannot look.
func ask(protocol uint8, at netip.AddrPort, device int) (uint32, error) {
	fd, err := unix.Socket(unix.AF_NETLINK, unix.SOCK_RAW|unix.SOCK_CLOEXEC, unix.NETLINK_SOCK_DIAG)
	if err != nil {
		return 0, err
	}
	defer unix.Close(fd)
	req := inetDiagReq{Family: unix.AF_INET, Protocol: protocol, States: 1 << tcpListen,
		ID: inetDiagID{Device: uint32(device), Cookie: ^uint64(0)}} // INET_DIAG_NOCOOKIE
	if at.Addr().Is6() {
		req.Family = unix.AF_INET6
	}
	binary.BigEndian.PutUint16(req.ID.Port[:], at.Port())
	copy(req.ID.IP[:], at.Addr().AsSlice())
	h := unix.NlMsghdr{Len: uint32(unix.SizeofNlMsghdr + binary.Size(req)), Type: unix.SOCK_DIAG_BY_FAMILY, Flags: unix.NLM_F_REQUEST}
	var b bytes.Buffer
	if err := errors.Join(binary.Write(&b, binary.NativeEndian, h), binary.Write(&b, binary.NativeEndian, req)); err != nil {
		return 0, err
	}
	if err := unix.Sendto(fd, b.Bytes(), 0, &unix.SockaddrNetlink{Family: unix.AF_NETLINK}); err != nil {
		return 0, err
	}
	buf := make([]byte, 8192)
	n, _, err := unix.Recvfrom(fd, buf, unix.MSG_DONTWAIT) // the kernel answers before Sendto is done
	if err != nil {
		return 0, err
	}
	r := bytes.NewReader(buf[:n])
	if err := binary.Read(r, binary.NativeEndian, &h); err != nil {
		return 0, err
	}
	if h.Type == unix.NLMSG_ERROR {
		var no int32
		if err := binary.Read(r, binary.NativeEndian, &no); err != nil {
			return 0, err
		}
		return 0, unix.Errno(-no)
	}
	var m inetDiagMsg
	if err := binary.Read(r, binary.NativeEndian, &m); err != nil {
		return 0, err
	}
	ip := netip.AddrFrom16(m.ID.IP)
	if m.Family == unix.AF_INET {
		ip = netip.AddrFrom4([4]byte(m.ID.IP[:4]))
	}
	// Where nobody listens at the address itself, it may be one for all addresses.
	if m.State != tcpListen || ip.Unmap() != at.Addr().Unmap() {
		return 0, unix.ENOENT
	}
	return m.Inode, nil
}
