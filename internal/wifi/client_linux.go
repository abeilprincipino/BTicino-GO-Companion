package wifi

import (
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"sync/atomic"

	"golang.org/x/sys/unix"
)

// sysClassNet is where the kernel lists network interfaces; a test points it
// at a fake tree.
var sysClassNet = "/sys/class/net"

// Interface returns the first wireless interface, the one that has a
// phy80211 link in sysfs, or "" when the intercom has none.
func Interface() (string, error) {
	entries, err := os.ReadDir(sysClassNet)
	if err != nil {
		return "", err
	}

	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		if _, err := os.Stat(filepath.Join(sysClassNet, entry.Name(), "phy80211")); err == nil {
			names = append(names, entry.Name())
		}
	}

	if len(names) == 0 {
		return "", nil
	}

	sort.Strings(names)

	return names[0], nil
}

// Client sends nl80211 power save requests. It opens a netlink socket per
// request: the requests are rare and this keeps no file descriptor open.
type Client struct {
	mu     sync.Mutex
	family uint16
	seq    atomic.Uint32
}

// NewClient returns a client; the nl80211 family is resolved on first use.
func NewClient() *Client {
	return &Client{}
}

// PowerSave reports whether power save is on for the interface.
func (c *Client) PowerSave(iface string) (bool, error) {
	ifindex, err := interfaceIndex(iface)
	if err != nil {
		return false, err
	}

	family, err := c.nl80211Family()
	if err != nil {
		return false, err
	}

	reply, err := c.exchange(family, 0, nl80211CmdGetPS, genlVersionNl80211, []attr{u32Attr(nl80211AttrIfindex, ifindex)})
	if err != nil {
		return false, fmt.Errorf("get power save of %s: %w", iface, err)
	}

	data, ok := findAttr(reply.attrs, nl80211AttrPSState)
	if !ok || len(data) < 4 {
		return false, fmt.Errorf("get power save of %s: reply without a power save state", iface)
	}

	return nativeUint32(data) == nl80211PSEnabled, nil
}

// SetPowerSave turns power save on or off for the interface.
func (c *Client) SetPowerSave(iface string, enabled bool) error {
	ifindex, err := interfaceIndex(iface)
	if err != nil {
		return err
	}

	family, err := c.nl80211Family()
	if err != nil {
		return err
	}

	state := uint32(nl80211PSDisabled)
	if enabled {
		state = nl80211PSEnabled
	}

	_, err = c.exchange(family, nlmFAck, nl80211CmdSetPS, genlVersionNl80211, []attr{
		u32Attr(nl80211AttrIfindex, ifindex),
		u32Attr(nl80211AttrPSState, state),
	})
	if err != nil {
		return fmt.Errorf("set power save of %s: %w", iface, err)
	}

	return nil
}

func (c *Client) nl80211Family() (uint16, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.family != 0 {
		return c.family, nil
	}

	reply, err := c.exchange(genlIDCtrl, 0, ctrlCmdGetFamily, genlVersionCtrl, []attr{stringAttr(ctrlAttrFamilyName, nl80211FamilyName)})
	if err != nil {
		return 0, fmt.Errorf("resolve the nl80211 family: %w", err)
	}

	data, ok := findAttr(reply.attrs, ctrlAttrFamilyID)
	if !ok || len(data) < 2 {
		return 0, errors.New("resolve the nl80211 family: reply without a family id")
	}

	c.family = nativeUint16(data)

	return c.family, nil
}

// exchange sends one request and returns its reply. With nlmFAck in flags the
// reply is the acknowledgement.
func (c *Client) exchange(family, flags uint16, cmd, version uint8, attrs []attr) (message, error) {
	fd, err := unix.Socket(unix.AF_NETLINK, unix.SOCK_RAW|unix.SOCK_CLOEXEC, unix.NETLINK_GENERIC)
	if err != nil {
		return message{}, fmt.Errorf("open netlink socket: %w", err)
	}
	defer unix.Close(fd)

	if err := unix.Bind(fd, &unix.SockaddrNetlink{Family: unix.AF_NETLINK}); err != nil {
		return message{}, fmt.Errorf("bind netlink socket: %w", err)
	}

	// A reply never takes long; the timeout keeps a stuck driver from
	// blocking the caller for good.
	timeout := unix.Timeval{Sec: 5}
	if err := unix.SetsockoptTimeval(fd, unix.SOL_SOCKET, unix.SO_RCVTIMEO, &timeout); err != nil {
		return message{}, fmt.Errorf("set netlink timeout: %w", err)
	}

	seq := c.seq.Add(1)
	request := encodeRequest(family, nlmFRequest|flags, seq, cmd, version, attrs)
	if err := unix.Sendto(fd, request, 0, &unix.SockaddrNetlink{Family: unix.AF_NETLINK}); err != nil {
		return message{}, fmt.Errorf("send netlink request: %w", err)
	}

	buf := make([]byte, os.Getpagesize())
	for {
		n, _, err := unix.Recvfrom(fd, buf, 0)
		if err != nil {
			return message{}, fmt.Errorf("read netlink reply: %w", err)
		}

		messages, err := decodeMessages(buf[:n])
		if err != nil {
			return message{}, err
		}

		for _, m := range messages {
			if m.seq != seq {
				continue
			}

			if m.typ == nlmsgError && m.errno != 0 {
				return message{}, errnoError("netlink request", m.errno)
			}

			return m, nil
		}
	}
}

func interfaceIndex(name string) (uint32, error) {
	iface, err := net.InterfaceByName(name)
	if err != nil {
		return 0, fmt.Errorf("wifi interface %s: %w", name, err)
	}

	return uint32(iface.Index), nil
}
