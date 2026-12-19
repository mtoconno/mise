package source

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/mtoconno/mise/internal/combustion"
	"github.com/mtoconno/mise/internal/telemetry"
	"tinygo.org/x/bluetooth"
)

var (
	uartService = mustUUID("6E400001-B5A3-F393-E0A9-E50E24DCCA9E")
	uartRX      = mustUUID("6E400002-B5A3-F393-E0A9-E50E24DCCA9E")
	uartTX      = mustUUID("6E400003-B5A3-F393-E0A9-E50E24DCCA9E")
)

func mustUUID(s string) bluetooth.UUID {
	u, err := bluetooth.ParseUUID(s)
	if err != nil {
		panic(err)
	}
	return u
}

// BLE reads Combustion devices directly over Bluetooth LE.
//
// It passively scans advertisements, which carry every probe's temperatures
// (directly or repeated by MeatNet nodes) and the Engine's set point. To get
// fan speed and the probe's own prediction, it also connects to one MeatNet
// node, preferring the Engine, and listens on its UART for Probe Status
// (0x45) and Engine Status (0x70) notifications.
type BLE struct {
	// Connect enables the node connection (needed for fan speed).
	Connect bool
	Log     *slog.Logger

	adapter *bluetooth.Adapter
	mu      sync.Mutex
	// candidates are nodes seen advertising, by product type preference.
	candidates map[string]nodeCandidate
	connected  bool
	lastStatus time.Time
}

type nodeCandidate struct {
	addr bluetooth.Address
	typ  combustion.ProductType
	seen time.Time
}

// Name implements Source.
func (b *BLE) Name() string { return "ble" }

// Run implements Source.
func (b *BLE) Run(ctx context.Context, out chan<- telemetry.Reading) error {
	if b.Log == nil {
		b.Log = slog.Default()
	}
	b.adapter = bluetooth.DefaultAdapter
	if err := b.adapter.Enable(); err != nil {
		return fmt.Errorf("enable bluetooth adapter: %w (on macOS, grant Bluetooth permission to your terminal app)", err)
	}
	b.candidates = map[string]nodeCandidate{}

	emit := func(r telemetry.Reading) {
		select {
		case out <- r:
		default: // never block the BLE callback
		}
	}

	// Scan blocks until StopScan; the connect loop stops and restarts it.
	startScan := func() {
		go func() {
			b.Log.Info("ble: scanning for Combustion devices")
			err := b.adapter.Scan(func(_ *bluetooth.Adapter, res bluetooth.ScanResult) {
				b.handleAdvert(res, emit)
			})
			if err != nil && ctx.Err() == nil {
				b.Log.Error("ble: scan failed", "err", err)
			}
		}()
	}
	startScan()

	if b.Connect {
		go b.connectLoop(ctx, emit, startScan)
	}

	<-ctx.Done()
	_ = b.adapter.StopScan()
	return nil
}

func (b *BLE) handleAdvert(res bluetooth.ScanResult, emit func(telemetry.Reading)) {
	for _, md := range res.ManufacturerData() {
		if md.CompanyID != combustion.VendorID || len(md.Data) == 0 {
			continue
		}
		data := append([]byte(nil), md.Data...)
		now := time.Now()
		pt := combustion.ProductType(data[0])
		switch pt {
		case combustion.ProductProbe:
			if p, err := combustion.ParseProbeAdvert(data); err == nil && p.Mode == combustion.ModeNormal {
				emit(telemetry.Reading{Time: now, Probe: telemetry.FromProbe(p)})
			}
		case combustion.ProductNode:
			// A node repeating a probe's advertisement.
			if p, err := combustion.ParseProbeAdvert(data); err == nil && p.Mode == combustion.ModeNormal {
				emit(telemetry.Reading{Time: now, Probe: telemetry.FromProbe(p)})
			}
			b.noteCandidate(res.Address, pt, now)
		case combustion.ProductEngine:
			if a, err := combustion.ParseEngineAdvert(data); err == nil {
				emit(telemetry.Reading{Time: now, Engine: telemetry.FromEngineAdvert(a)})
			}
			b.noteCandidate(res.Address, pt, now)
		case combustion.ProductGauge:
			// A Gauge's own advert (its node adverts, repeating probes,
			// arrive as ProductNode).
			if g, err := combustion.ParseGaugeAdvert(data); err == nil {
				emit(telemetry.Reading{Time: now, Gauge: telemetry.FromGauge(g)})
			}
			b.noteCandidate(res.Address, pt, now)
		case combustion.ProductDisplay, combustion.ProductBooster:
			b.noteCandidate(res.Address, pt, now)
		}
	}
}

func (b *BLE) noteCandidate(addr bluetooth.Address, typ combustion.ProductType, now time.Time) {
	b.mu.Lock()
	defer b.mu.Unlock()
	c := b.candidates[addr.String()]
	c.addr, c.seen = addr, now
	if typ != combustion.ProductNode || c.typ == 0 {
		c.typ = typ
	}
	b.candidates[addr.String()] = c
}

// bestCandidate prefers an Engine (the only source of fan data), then any
// other recently seen node.
func (b *BLE) bestCandidate() (nodeCandidate, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	var best nodeCandidate
	found := false
	for k, c := range b.candidates {
		if time.Since(c.seen) > 30*time.Second {
			if time.Since(c.seen) > 10*time.Minute {
				delete(b.candidates, k) // gone (a neighbour's device, a probe put away)
			}
			continue
		}
		if !found || (c.typ == combustion.ProductEngine && best.typ != combustion.ProductEngine) {
			best, found = c, true
		}
	}
	return best, found
}

func (b *BLE) connectLoop(ctx context.Context, emit func(telemetry.Reading), restartScan func()) {
	backoff := 5 * time.Second
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff):
		}
		c, ok := b.bestCandidate()
		if !ok {
			continue
		}
		b.Log.Info("ble: connecting to node", "type", c.typ.String(), "addr", c.addr.String())
		// Some stacks (BlueZ) cannot connect while scanning.
		_ = b.adapter.StopScan()
		dev, err := b.adapter.Connect(c.addr, bluetooth.ConnectionParams{})
		if ctx.Err() != nil { // shut down while connecting: don't resume scanning
			if err == nil {
				_ = dev.Disconnect()
			}
			return
		}
		restartScan()
		if err != nil {
			b.Log.Warn("ble: connect failed", "err", err)
			backoff = min(backoff*2, time.Minute)
			continue
		}
		if err := b.subscribe(dev, emit); err != nil {
			b.Log.Warn("ble: subscribe failed", "err", err)
			_ = dev.Disconnect()
			backoff = min(backoff*2, time.Minute)
			continue
		}
		backoff = 5 * time.Second
		b.mu.Lock()
		b.connected, b.lastStatus = true, time.Now()
		b.mu.Unlock()
		b.Log.Info("ble: subscribed to node UART", "type", c.typ.String())

		// Watchdog: drop and reconnect if notifications stop.
		for b.isAlive(ctx) {
			select {
			case <-ctx.Done():
			case <-time.After(10 * time.Second):
			}
		}
		_ = dev.Disconnect()
		b.mu.Lock()
		b.connected = false
		b.mu.Unlock()
		if ctx.Err() != nil {
			return
		}
		b.Log.Warn("ble: node connection lost; reconnecting")
	}
}

func (b *BLE) isAlive(ctx context.Context) bool {
	if ctx.Err() != nil {
		return false
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return time.Since(b.lastStatus) < 45*time.Second
}

func (b *BLE) subscribe(dev bluetooth.Device, emit func(telemetry.Reading)) error {
	svcs, err := dev.DiscoverServices([]bluetooth.UUID{uartService})
	if err != nil || len(svcs) == 0 {
		return fmt.Errorf("discover UART service: %v", err)
	}
	chars, err := svcs[0].DiscoverCharacteristics([]bluetooth.UUID{uartRX, uartTX})
	if err != nil {
		return fmt.Errorf("discover UART characteristics: %w", err)
	}
	var tx *bluetooth.DeviceCharacteristic
	for i := range chars {
		if chars[i].UUID() == uartTX {
			tx = &chars[i]
		}
	}
	if tx == nil {
		return fmt.Errorf("UART TX characteristic not found")
	}
	var stream combustion.NodeStream
	var smu sync.Mutex
	return tx.EnableNotifications(func(buf []byte) {
		smu.Lock()
		msgs := stream.Feed(buf)
		smu.Unlock()
		now := time.Now()
		for _, m := range msgs {
			if m.IsResponse {
				continue
			}
			switch m.Type {
			case combustion.MsgProbeStatus:
				if p, err := combustion.ParseNodeProbeStatus(m.Payload); err == nil && p.Mode == combustion.ModeNormal {
					b.touch(now)
					emit(telemetry.Reading{Time: now, Probe: telemetry.FromProbe(p)})
				}
			case combustion.MsgEngineStatus:
				if e, err := combustion.ParseEngineStatus(m.Payload); err == nil {
					b.touch(now)
					emit(telemetry.Reading{Time: now, Engine: telemetry.FromEngineStatus(e)})
				}
			case combustion.MsgGaugeStatus:
				if g, err := combustion.ParseGaugeStatus(m.Payload); err == nil {
					b.touch(now)
					emit(telemetry.Reading{Time: now, Gauge: telemetry.FromGauge(g)})
				}
			case combustion.MsgHeartbeat:
				b.touch(now)
			}
		}
	})
}

func (b *BLE) touch(t time.Time) {
	b.mu.Lock()
	b.lastStatus = t
	b.mu.Unlock()
}
