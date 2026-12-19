package combustion

import "fmt"

// MsgGaugeStatus is the Gauge Status UART notification (Giant Grill Gauge).
const MsgGaugeStatus uint8 = 0x60

// Gauge is a Combustion Giant Grill Gauge reading: one high-temperature
// sensor that sits in the pit. It comes from the Gauge's own advertisement
// or from a Gauge Status (0x60) message relayed by a MeatNet node.
type Gauge struct {
	Serial        string
	TempC         float64 // meaningful only when SensorPresent
	SensorPresent bool
	Overheating   bool
	BatteryLow    bool
	// ID is the user-assigned Gauge ID as stored (0 is shown as "ID 1");
	// HasID is false for firmware that doesn't send one.
	ID    uint8
	HasID bool
}

func decodeGaugeFlags(g *Gauge, b byte) {
	g.SensorPresent = b&0x01 != 0
	g.Overheating = b&0x02 != 0
	g.BatteryLow = b&0x04 != 0
}

// gaugeAdvertMin covers type, serial, temperature and status flags; the
// alarm, preference and ID fields that follow are optional here.
const gaugeAdvertMin = 1 + 10 + 2 + 1

// ParseGaugeAdvert decodes a Gauge advertisement (manufacturer data without
// the vendor ID).
func ParseGaugeAdvert(data []byte) (*Gauge, error) {
	if len(data) < gaugeAdvertMin {
		return nil, fmt.Errorf("gauge advert too short: %d bytes", len(data))
	}
	if ProductType(data[0]) != ProductGauge {
		return nil, fmt.Errorf("not a gauge advert: product type %d", data[0])
	}
	g := &Gauge{Serial: asciiSerial(data[1:11]), TempC: temperaturePoint(data[11:13])}
	decodeGaugeFlags(g, data[13])
	if len(data) >= 21 {
		g.ID, g.HasID = data[20], true
	}
	return g, g.check()
}

// gaugeStatusMin covers serial, session, sample period, temperature and flags.
const gaugeStatusMin = 10 + 4 + 2 + 2 + 1

// ParseGaugeStatus decodes the payload of a Gauge Status (0x60) message.
func ParseGaugeStatus(p []byte) (*Gauge, error) {
	if len(p) < gaugeStatusMin {
		return nil, fmt.Errorf("gauge status too short: %d bytes", len(p))
	}
	g := &Gauge{Serial: asciiSerial(p[0:10]), TempC: temperaturePoint(p[16:18])}
	decodeGaugeFlags(g, p[18])
	if len(p) >= 35 {
		g.ID, g.HasID = p[34], true
	}
	return g, g.check()
}

func (g *Gauge) check() error {
	if g.Serial == "" {
		return fmt.Errorf("gauge packet has no serial")
	}
	return nil
}
