package wifi

import (
	"bytes"
	"encoding/binary"
	"errors"
	"testing"
)

func TestEncodeRequestSetPowerSave(t *testing.T) {
	msg := encodeRequest(0x1c, nlmFRequest|nlmFAck, 7, nl80211CmdSetPS, genlVersionNl80211, []attr{
		u32Attr(nl80211AttrIfindex, 3),
		u32Attr(nl80211AttrPSState, nl80211PSDisabled),
	})

	// Header 16 + genl 4 + two u32 attributes of 8 bytes.
	if len(msg) != 36 {
		t.Fatalf("length = %d, want 36", len(msg))
	}

	ne := binary.NativeEndian
	if got := ne.Uint32(msg[0:4]); got != 36 {
		t.Errorf("nlmsg_len = %d, want 36", got)
	}

	if got := ne.Uint16(msg[4:6]); got != 0x1c {
		t.Errorf("family = %#x, want 0x1c", got)
	}

	if got := ne.Uint16(msg[6:8]); got != nlmFRequest|nlmFAck {
		t.Errorf("flags = %#x", got)
	}

	if got := ne.Uint32(msg[8:12]); got != 7 {
		t.Errorf("seq = %d, want 7", got)
	}

	if msg[16] != nl80211CmdSetPS || msg[17] != genlVersionNl80211 {
		t.Errorf("genl header = %v", msg[16:20])
	}

	attrs, err := decodeAttrs(msg[20:])
	if err != nil {
		t.Fatal(err)
	}

	if len(attrs) != 2 || attrs[0].typ != nl80211AttrIfindex || attrs[1].typ != nl80211AttrPSState {
		t.Fatalf("attrs = %+v", attrs)
	}

	if ne.Uint32(attrs[0].data) != 3 || ne.Uint32(attrs[1].data) != nl80211PSDisabled {
		t.Errorf("attr values = %v %v", attrs[0].data, attrs[1].data)
	}
}

func TestEncodeRequestPadsStringAttribute(t *testing.T) {
	msg := encodeRequest(genlIDCtrl, nlmFRequest, 1, ctrlCmdGetFamily, genlVersionCtrl, []attr{
		stringAttr(ctrlAttrFamilyName, nl80211FamilyName),
	})

	// "nl80211\0" is 8 bytes: attribute 12, no padding; total 32.
	if len(msg) != 32 {
		t.Fatalf("length = %d, want 32", len(msg))
	}

	attrs, err := decodeAttrs(msg[20:])
	if err != nil {
		t.Fatal(err)
	}

	if !bytes.Equal(attrs[0].data, []byte("nl80211\x00")) {
		t.Errorf("family name = %q", attrs[0].data)
	}
}

func TestDecodeMessagesReply(t *testing.T) {
	// A GET_POWER_SAVE reply carries the state attribute after the genl header.
	reply := encodeRequest(0x1c, 0, 9, nl80211CmdGetPS, 1, []attr{u32Attr(nl80211AttrPSState, nl80211PSEnabled)})

	messages, err := decodeMessages(reply)
	if err != nil {
		t.Fatal(err)
	}

	if len(messages) != 1 || messages[0].seq != 9 {
		t.Fatalf("messages = %+v", messages)
	}

	data, ok := findAttr(messages[0].attrs, nl80211AttrPSState)
	if !ok || nativeUint32(data) != nl80211PSEnabled {
		t.Errorf("state = %v %v", data, ok)
	}
}

func errorMessage(seq uint32, errno int32) []byte {
	msg := make([]byte, nlmsgHeaderLen+4+nlmsgHeaderLen)
	ne := binary.NativeEndian
	ne.PutUint32(msg[0:4], uint32(len(msg)))
	ne.PutUint16(msg[4:6], nlmsgError)
	ne.PutUint32(msg[8:12], seq)
	ne.PutUint32(msg[16:20], uint32(errno))

	return msg
}

func TestDecodeMessagesErrorAndAck(t *testing.T) {
	buf := append(errorMessage(3, 0), errorMessage(4, -95)...)

	messages, err := decodeMessages(buf)
	if err != nil {
		t.Fatal(err)
	}

	if len(messages) != 2 {
		t.Fatalf("messages = %+v", messages)
	}

	if messages[0].typ != nlmsgError || messages[0].errno != 0 {
		t.Errorf("ack = %+v", messages[0])
	}

	if messages[1].errno != -95 {
		t.Errorf("error = %+v", messages[1])
	}
}

func TestDecodeRejectsBadLengths(t *testing.T) {
	msg := errorMessage(1, 0)
	binary.NativeEndian.PutUint32(msg[0:4], 200)

	if _, err := decodeMessages(msg); err == nil {
		t.Error("message longer than the buffer was accepted")
	}

	if _, err := decodeAttrs([]byte{2, 0, 1, 0}); err == nil {
		t.Error("attribute shorter than its header was accepted")
	}
}

func TestErrnoError(t *testing.T) {
	if err := errnoError("op", -95); !errors.Is(err, ErrUnsupported) {
		t.Errorf("EOPNOTSUPP = %v, want ErrUnsupported", err)
	}

	if err := errnoError("op", -2); !errors.Is(err, ErrUnsupported) {
		t.Errorf("ENOENT = %v, want ErrUnsupported", err)
	}

	if err := errnoError("op", -1); err == nil || errors.Is(err, ErrUnsupported) {
		t.Errorf("EPERM = %v", err)
	}
}
