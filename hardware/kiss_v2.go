package hardware

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"time"
)

// Capabilities are the optional controls a modem reports, as HW_CAP_* bits.
type Capabilities uint32

const (
	HW_CAP_AGC_RESET       Capabilities = 1 << 0
	HW_CAP_FEM_RX_GAIN     Capabilities = 1 << 1
	HW_CAP_FEM_TX_GAIN     Capabilities = 1 << 2
	HW_CAP_RX_BOOSTED_GAIN Capabilities = 1 << 3
)

// Has reports whether every bit of want is set.
func (c Capabilities) Has(want Capabilities) bool { return c&want == want }

// FEM gain bits for SetFEMState and FEMState.
const (
	HW_FEM_RX_GAIN byte = 1 << 0 // LNA enabled
	HW_FEM_TX_GAIN byte = 1 << 1 // PA high gain
)

// FEMState is the external front-end module's gain, as HW_FEM_* bits.
type FEMState struct {
	Supported byte // gains this board can control
	Enabled   byte // gains that are on
}

// maxAGCResetInterval is the firmware's KISS_AGC_RESET_MAX_SEC.
const maxAGCResetInterval = 1020 * time.Second

// Capabilities returns the modem's optional controls, or none for firmware before protocol version 2.
func (m *KissModem) Capabilities(ctx context.Context) (Capabilities, error) {
	data, err := m.requestN(ctx, HW_CMD_GET_CAPABILITIES, nil, HW_CMD_GET_CAPABILITIES, 4)
	if errors.Is(err, ErrHwUnknownCommand) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	return Capabilities(binary.LittleEndian.Uint32(data)), nil
}

// AGCResetInterval returns how often the modem resets its radio's AGC; 0 is never.
func (m *KissModem) AGCResetInterval(ctx context.Context) (time.Duration, error) {
	return m.agcResetInterval(ctx, HW_CMD_GET_AGC_RESET_INTERVAL, nil)
}

// SetAGCResetInterval sets the AGC reset interval, up to 1020 s, and returns the one in effect: the firmware rounds down to
// 4 s steps, so under 4 s turns it off. It is lost when the modem reboots.
func (m *KissModem) SetAGCResetInterval(ctx context.Context, d time.Duration) (time.Duration, error) {
	if d < 0 || d > maxAGCResetInterval {
		return 0, fmt.Errorf("kiss: agc reset interval %v outside 0..%v", d, maxAGCResetInterval)
	}
	return m.agcResetInterval(ctx, HW_CMD_SET_AGC_RESET_INTERVAL, binary.LittleEndian.AppendUint16(nil, uint16(d/time.Second)))
}

func (m *KissModem) agcResetInterval(ctx context.Context, cmd byte, payload []byte) (time.Duration, error) {
	data, err := m.requestN(ctx, cmd, payload, HW_CMD_GET_AGC_RESET_INTERVAL, 2)
	if err != nil {
		return 0, err
	}
	return time.Duration(binary.LittleEndian.Uint16(data)) * time.Second, nil
}

// FEMState returns the external front-end module's gain.
func (m *KissModem) FEMState(ctx context.Context) (FEMState, error) {
	return m.femState(ctx, HW_CMD_GET_FEM_STATE, nil)
}

// SetFEMState switches the gains in apply to their bit in enable and returns the state read back, which differs from
// enable where a change did not take effect. A gain the board lacks fails with ErrHwUnsupported and changes nothing.
// The firmware holds the change, and its answer, until a packet on air is done.
func (m *KissModem) SetFEMState(ctx context.Context, apply, enable byte) (FEMState, error) {
	return m.femState(ctx, HW_CMD_SET_FEM_STATE, []byte{apply, enable})
}

func (m *KissModem) femState(ctx context.Context, cmd byte, payload []byte) (FEMState, error) {
	data, err := m.requestN(ctx, cmd, payload, HW_CMD_GET_FEM_STATE, 2)
	if err != nil {
		return FEMState{}, err
	}
	return FEMState{Supported: data[0], Enabled: data[1]}, nil
}

// RxBoostedGain reports whether the radio chip's boosted receive gain is on.
func (m *KissModem) RxBoostedGain(ctx context.Context) (bool, error) {
	return m.rxBoostedGain(ctx, HW_CMD_GET_RX_BOOSTED_GAIN, nil)
}

// SetRxBoostedGain switches the radio chip's boosted receive gain and returns the state read back. It fails with
// ErrHwTxBusy while a packet is on air, so retry later. It is lost when the modem reboots.
func (m *KissModem) SetRxBoostedGain(ctx context.Context, on bool) (bool, error) {
	val := byte(0)
	if on {
		val = 1
	}
	return m.rxBoostedGain(ctx, HW_CMD_SET_RX_BOOSTED_GAIN, []byte{val})
}

func (m *KissModem) rxBoostedGain(ctx context.Context, cmd byte, payload []byte) (bool, error) {
	data, err := m.requestN(ctx, cmd, payload, HW_CMD_GET_RX_BOOSTED_GAIN, 1)
	if err != nil {
		return false, err
	}
	return data[0] != 0, nil
}

// requestN sends cmd and waits for the answer to replyTo, which must hold at least n bytes.
func (m *KissModem) requestN(ctx context.Context, cmd byte, payload []byte, replyTo byte, n int) ([]byte, error) {
	data, err := m.requestFor(ctx, cmd, payload, HwResp(replyTo))
	if err != nil {
		return nil, err
	}
	if len(data) < n {
		return nil, fmt.Errorf("kiss: reply to 0x%02X too short: %d bytes", cmd, len(data))
	}
	return data, nil
}
