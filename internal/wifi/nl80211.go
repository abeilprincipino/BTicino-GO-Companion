// Package wifi reads and sets the power save mode of the intercom's Wi-Fi
// interface by talking nl80211 to the kernel over generic netlink, the same
// requests `iw dev <if> get|set power_save` sends.
package wifi

import (
	"encoding/binary"
	"errors"
	"fmt"
)

// Generic netlink and nl80211 numbers, from linux/netlink.h, linux/genetlink.h
// and linux/nl80211.h. They are part of the kernel ABI.
const (
	nlmsgError = 0x2

	nlmFRequest = 0x1
	nlmFAck     = 0x4

	genlIDCtrl          = 0x10
	ctrlCmdGetFamily    = 0x3
	ctrlAttrFamilyID    = 0x1
	ctrlAttrFamilyName  = 0x2
	nl80211FamilyName   = "nl80211"
	nl80211CmdSetPS     = 0x3d
	nl80211CmdGetPS     = 0x3e
	nl80211AttrIfindex  = 0x3
	nl80211AttrPSState  = 0x5d
	nl80211PSDisabled   = 0
	nl80211PSEnabled    = 1
	nlmsgHeaderLen      = 16
	genlHeaderLen       = 4
	nlattrHeaderLen     = 4
	netlinkAlignment    = 4
	genlVersionCtrl     = 1
	genlVersionNl80211  = 0
	errnoNotSupported   = 95 // EOPNOTSUPP
	errnoNoDevice       = 19 // ENODEV
	errnoNotPermitted   = 1  // EPERM
	errnoNoSuchProtocol = 2  // ENOENT, returned for an unknown family
)

// ErrUnsupported means the kernel or the driver does not support power save
// requests for the interface.
var ErrUnsupported = errors.New("wifi power save is not supported")

// attr is one netlink attribute.
type attr struct {
	typ  uint16
	data []byte
}

func align(n int) int {
	return (n + netlinkAlignment - 1) &^ (netlinkAlignment - 1)
}

// encodeRequest builds a generic netlink request.
func encodeRequest(family uint16, flags uint16, seq uint32, cmd, version uint8, attrs []attr) []byte {
	length := nlmsgHeaderLen + genlHeaderLen
	for _, a := range attrs {
		length += align(nlattrHeaderLen + len(a.data))
	}

	msg := make([]byte, length)
	binary.NativeEndian.PutUint32(msg[0:4], uint32(length))
	binary.NativeEndian.PutUint16(msg[4:6], family)
	binary.NativeEndian.PutUint16(msg[6:8], flags)
	binary.NativeEndian.PutUint32(msg[8:12], seq)
	// msg[12:16] is the port id: 0 lets the kernel fill it in.
	msg[16] = cmd
	msg[17] = version

	offset := nlmsgHeaderLen + genlHeaderLen
	for _, a := range attrs {
		binary.NativeEndian.PutUint16(msg[offset:offset+2], uint16(nlattrHeaderLen+len(a.data)))
		binary.NativeEndian.PutUint16(msg[offset+2:offset+4], a.typ)
		copy(msg[offset+nlattrHeaderLen:], a.data)
		offset += align(nlattrHeaderLen + len(a.data))
	}

	return msg
}

func u32Attr(typ uint16, value uint32) attr {
	data := make([]byte, 4)
	binary.NativeEndian.PutUint32(data, value)

	return attr{typ: typ, data: data}
}

func stringAttr(typ uint16, value string) attr {
	return attr{typ: typ, data: append([]byte(value), 0)}
}

// message is one parsed netlink message.
type message struct {
	typ   uint16
	seq   uint32
	errno int32 // set for nlmsgError; 0 is an acknowledgement
	attrs []attr
}

// decodeMessages parses a datagram, which may hold several messages.
func decodeMessages(buf []byte) ([]message, error) {
	var messages []message

	for len(buf) >= nlmsgHeaderLen {
		length := int(binary.NativeEndian.Uint32(buf[0:4]))
		if length < nlmsgHeaderLen || length > len(buf) {
			return nil, fmt.Errorf("netlink message length %d out of range", length)
		}

		m := message{
			typ: binary.NativeEndian.Uint16(buf[4:6]),
			seq: binary.NativeEndian.Uint32(buf[8:12]),
		}
		body := buf[nlmsgHeaderLen:length]

		switch {
		case m.typ == nlmsgError:
			if len(body) < 4 {
				return nil, errors.New("short netlink error message")
			}
			m.errno = int32(binary.NativeEndian.Uint32(body[0:4]))
		case len(body) >= genlHeaderLen:
			attrs, err := decodeAttrs(body[genlHeaderLen:])
			if err != nil {
				return nil, err
			}
			m.attrs = attrs
		}

		messages = append(messages, m)
		buf = buf[min(align(length), len(buf)):]
	}

	return messages, nil
}

func decodeAttrs(buf []byte) ([]attr, error) {
	var attrs []attr

	for len(buf) >= nlattrHeaderLen {
		length := int(binary.NativeEndian.Uint16(buf[0:2]))
		if length < nlattrHeaderLen || length > len(buf) {
			return nil, fmt.Errorf("netlink attribute length %d out of range", length)
		}

		// The two top bits are the nested and byte order flags.
		attrs = append(attrs, attr{
			typ:  binary.NativeEndian.Uint16(buf[2:4]) & 0x3fff,
			data: buf[nlattrHeaderLen:length],
		})
		buf = buf[min(align(length), len(buf)):]
	}

	return attrs, nil
}

func findAttr(attrs []attr, typ uint16) ([]byte, bool) {
	for _, a := range attrs {
		if a.typ == typ {
			return a.data, true
		}
	}

	return nil, false
}

// errnoError turns a netlink error code into an error.
func errnoError(op string, errno int32) error {
	code := -errno
	switch code {
	case errnoNotSupported, errnoNoSuchProtocol:
		return fmt.Errorf("%s: %w (errno %d)", op, ErrUnsupported, code)
	case errnoNoDevice:
		return fmt.Errorf("%s: no such wifi interface (errno %d)", op, code)
	case errnoNotPermitted:
		return fmt.Errorf("%s: not permitted (errno %d)", op, code)
	default:
		return fmt.Errorf("%s: netlink errno %d", op, code)
	}
}

func nativeUint32(b []byte) uint32 { return binary.NativeEndian.Uint32(b) }

func nativeUint16(b []byte) uint16 { return binary.NativeEndian.Uint16(b) }
