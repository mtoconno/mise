package combustion

import "fmt"

// FanState is the Engine's blower state.
type FanState uint8

const (
	FanPowerDown FanState = 0
	FanPaused    FanState = 1
	FanLidOpen   FanState = 2
	FanOff       FanState = 3
	FanOn        FanState = 4
)

func (f FanState) String() string {
	switch f {
	case FanPowerDown:
		return "power_down"
	case FanPaused:
		return "paused"
	case FanLidOpen:
		return "lid_open"
	case FanOff:
		return "off"
	case FanOn:
		return "on"
	default:
		return "unknown"
	}
}

// EngineFlags are the Engine Status Flags bits.
type EngineFlags struct {
	AppMode              bool
	ControlConnected     bool
	LidOpen              bool
	FixedSpeed           bool
	ControlSensorMissing bool
}

func decodeEngineFlags(b byte) EngineFlags {
	return EngineFlags{
		AppMode:              b&0x01 != 0,
		ControlConnected:     b&0x02 != 0,
		LidOpen:              b&0x04 != 0,
		FixedSpeed:           b&0x08 != 0,
		ControlSensorMissing: b&0x10 != 0,
	}
}

// temperaturePoint decodes the Engine's 13-bit set point encoding.
func temperaturePoint(b []byte) float64 {
	raw := bits(b, 0, 13)
	return float64(raw)*0.1 - 20
}

// EngineAdvert is the Engine-specific advertisement.
type EngineAdvert struct {
	Serial    string
	SetPointC float64
	Flags     EngineFlags
}

const engineAdvertLen = 1 + 10 + 2 + 1 + 1

// ParseEngineAdvert decodes an Engine advertisement (manufacturer data
// without the vendor ID).
func ParseEngineAdvert(data []byte) (*EngineAdvert, error) {
	if len(data) < engineAdvertLen {
		return nil, fmt.Errorf("engine advert too short: %d bytes", len(data))
	}
	if ProductType(data[0]) != ProductEngine {
		return nil, fmt.Errorf("not an engine advert: product type %d", data[0])
	}
	return &EngineAdvert{
		Serial:    asciiSerial(data[1:11]),
		SetPointC: temperaturePoint(data[11:13]),
		Flags:     decodeEngineFlags(data[13]),
	}, nil
}

// EngineStatus is the decoded Engine Status (0x70) UART notification.
type EngineStatus struct {
	Serial          string
	SessionID       uint32
	SamplePeriodMs  uint16
	BatteryLevel    uint8 // 0 ok, 1 low, 2 critical
	BatteryState    uint8 // 0 not charging, 1 charging, 2 full
	BatteryVolts    float64
	SetPointC       float64
	ControlTempC    float64
	ControlType     ProductType
	Flags           EngineFlags
	FanState        FanState
	DutyPct         uint8
	CommandedPct    uint8
	MeasuredPct     uint8
	FanOffMs        uint32
	FanOnMs         uint32
	ControllerState uint8 // 0 idle, 1 startup, 2 probe, 3 observe, 4 rest
	ReachedSetPoint bool
	SmoothedTempC   float64
	DriftCPerSec    float64
	KnobAngleDeg    float64
}

// ControlTempValid reports whether ControlTempC is a live reading.
func (e *EngineStatus) ControlTempValid() bool {
	return e.Flags.ControlConnected && !e.Flags.ControlSensorMissing
}

const engineStatusLen = 71

// ParseEngineStatus decodes the payload of an Engine Status (0x70) message.
func ParseEngineStatus(p []byte) (*EngineStatus, error) {
	if len(p) < engineStatusLen-5 { // knob + charging fault are optional tail fields
		return nil, fmt.Errorf("engine status too short: %d bytes", len(p))
	}
	e := &EngineStatus{
		Serial:          asciiSerial(p[0:10]),
		SessionID:       u32(p[10:14]),
		SamplePeriodMs:  u16(p[14:16]),
		BatteryLevel:    p[24],
		BatteryState:    p[25],
		BatteryVolts:    float64(p[26]) / 10,
		SetPointC:       temperaturePoint(p[27:29]),
		ControlTempC:    temperaturePoint(p[29:31]),
		ControlType:     ProductType(p[31]),
		Flags:           decodeEngineFlags(p[44]),
		FanState:        FanState(p[45]),
		DutyPct:         p[46],
		CommandedPct:    p[47],
		MeasuredPct:     p[48],
		FanOffMs:        u32(p[49:53]),
		FanOnMs:         u32(p[53:57]),
		ControllerState: p[57],
		ReachedSetPoint: p[60]&0x01 != 0,
		SmoothedTempC:   float64(u16(p[61:63])) / 10,
		DriftCPerSec:    float64(int8(p[64])) / 1000,
	}
	if len(p) >= 70 {
		e.KnobAngleDeg = float64(u16(p[68:70])) / 10
	}
	return e, nil
}
