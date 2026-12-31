package source

import (
	"context"
	"errors"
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

	radio  radio
	timing bleTiming

	// scanMu is held while the scan is stopped, for a connection attempt or
	// a restart. scanDone closes when the current scan has ended; nil when
	// none was started.
	scanMu   sync.Mutex
	scanDone chan struct{}

	mu sync.Mutex
	// candidates are nodes seen advertising, by product type preference.
	candidates map[string]nodeCandidate
	lastStatus time.Time // the connected node's last notification
	lastHeard  time.Time // anything at all over Bluetooth
	scanStart  time.Time // when the current scan began
}

// radio is the part of bluetooth.Adapter that BLE uses.
type radio interface {
	Enable() error
	Scan(func(*bluetooth.Adapter, bluetooth.ScanResult)) error
	StopScan() error
	Connect(bluetooth.Address, bluetooth.ConnectionParams) (bluetooth.Device, error)
}

type bleTiming struct {
	enableRetry time.Duration // between attempts to turn the adapter on
	silence     time.Duration // nothing heard for this long: restart the scan
	connectWait time.Duration // before the first connection attempt, and after a lost one
	connectMax  time.Duration // give up on a connection attempt
}

var defaultTiming = bleTiming{
	enableRetry: 10 * time.Second,
	silence:     time.Minute,
	connectWait: 5 * time.Second,
	connectMax:  30 * time.Second,
}

type nodeCandidate struct {
	addr bluetooth.Address
	typ  combustion.ProductType
	seen time.Time
}

// Name implements Source.
func (b *BLE) Name() string { return "ble" }

// Run implements Source. Bluetooth may be off at the start, or go away and
// come back during a cook: Run keeps trying until ctx is done.
func (b *BLE) Run(ctx context.Context, out chan<- telemetry.Reading) error {
	if b.Log == nil {
		b.Log = slog.Default()
	}
	if b.radio == nil {
		b.radio = bluetooth.DefaultAdapter
	}
	if b.timing == (bleTiming{}) {
		b.timing = defaultTiming
	}
	if !b.enable(ctx) {
		return nil
	}
	b.candidates = map[string]nodeCandidate{}

	emit := func(r telemetry.Reading) {
		select {
		case out <- r:
		default: // never block the BLE callback
		}
	}

	b.Log.Info("ble: scanning for Combustion devices")
	b.scanMu.Lock()
	b.startScan(ctx, emit)
	b.scanMu.Unlock()
	if b.Connect {
		go b.connectLoop(ctx, emit)
	}
	b.watchScan(ctx, emit)
	// Locked: a connection attempt has stopped the scan, and won't resume it
	// now that ctx is done.
	if b.scanMu.TryLock() {
		b.stopScan()
		b.scanMu.Unlock()
	}
	return nil
}

// enable turns the adapter on, trying again until it works. It is false if
// ctx ended first.
func (b *BLE) enable(ctx context.Context) bool {
	for tries := 0; ; tries++ {
		err := b.radio.Enable()
		if err == nil {
			if tries > 0 {
				b.Log.Info("ble: Bluetooth is on")
			}
			return ctx.Err() == nil
		}
		if tries == 0 {
			b.Log.Error("ble: can't use Bluetooth yet; will keep trying (is it on? on macOS, your terminal app also needs Bluetooth permission)", "err", err)
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(b.timing.enableRetry):
		}
	}
}

// startScan starts scanning in the background. The caller holds scanMu.
func (b *BLE) startScan(ctx context.Context, emit func(telemetry.Reading)) {
	b.mu.Lock()
	b.scanStart = time.Now()
	b.mu.Unlock()
	done := make(chan struct{})
	b.scanDone = done
	go func() {
		defer close(done)
		err := b.radio.Scan(func(_ *bluetooth.Adapter, res bluetooth.ScanResult) {
			b.heard(time.Now())
			b.handleAdvert(res, emit)
		})
		if err != nil && ctx.Err() == nil {
			b.Log.Warn("ble: scan failed; will try again", "err", err) // see watchScan
		}
	}()
}

// stopScan stops the scan and waits for it to end. The caller holds scanMu.
func (b *BLE) stopScan() {
	if b.scanDone == nil {
		return
	}
	defer func() { b.scanDone = nil }()
	// StopScan fails if Scan has not got going yet, so ask until it works.
	// Then leave it a second: on Windows, asking again just as the scan ends
	// can crash.
	for giveUp := time.Now().Add(5 * time.Second); time.Now().Before(giveUp); {
		wait := 50 * time.Millisecond
		if b.radio.StopScan() == nil {
			wait = time.Second
		}
		select {
		case <-b.scanDone:
			return
		case <-time.After(wait):
		}
	}
	b.Log.Warn("ble: the scan did not stop")
}

// watchScan restarts the scan whenever nothing has been heard for a while.
// When Bluetooth is switched off and on (or the computer sleeps) a scan goes
// quiet without an error, and never picks up again by itself.
func (b *BLE) watchScan(ctx context.Context, emit func(telemetry.Reading)) {
	tick := time.NewTicker(b.timing.silence / 4)
	defer tick.Stop()
	quiet := false
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		b.mu.Lock()
		alive := b.lastHeard.After(b.scanStart)
		silent := time.Since(b.lastHeard) >= b.timing.silence && time.Since(b.scanStart) >= b.timing.silence
		b.mu.Unlock()
		if quiet && alive {
			quiet = false
			b.Log.Info("ble: hearing devices again")
		}
		if !silent {
			continue
		}
		if !b.scanMu.TryLock() {
			continue // connecting, which restarts the scan itself
		}
		if !quiet {
			b.Log.Warn("ble: nothing heard over Bluetooth; restarting the scan until something is")
		}
		quiet = true
		b.stopScan()
		b.startScan(ctx, emit)
		b.scanMu.Unlock()
	}
}

// heard notes that Bluetooth is alive.
func (b *BLE) heard(now time.Time) {
	b.mu.Lock()
	b.lastHeard = now
	b.mu.Unlock()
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

func (b *BLE) connectLoop(ctx context.Context, emit func(telemetry.Reading)) {
	backoff := b.timing.connectWait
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
		b.scanMu.Lock()
		b.stopScan()
		dev, err := b.connect(ctx, c.addr)
		if ctx.Err() != nil { // shut down while connecting: don't resume scanning
			b.scanMu.Unlock()
			if err == nil {
				_ = dev.Disconnect()
			}
			return
		}
		b.startScan(ctx, emit)
		b.scanMu.Unlock()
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
		backoff = b.timing.connectWait
		b.touch(time.Now())
		b.Log.Info("ble: subscribed to node UART", "type", c.typ.String())

		// Watchdog: drop and reconnect if notifications stop.
		for b.isAlive(ctx) {
			select {
			case <-ctx.Done():
			case <-time.After(10 * time.Second):
			}
		}
		_ = dev.Disconnect()
		if ctx.Err() != nil {
			return
		}
		b.Log.Warn("ble: node connection lost; reconnecting")
	}
}

// connect is radio.Connect with a time limit: if Bluetooth goes off during
// the attempt, some stacks never answer.
func (b *BLE) connect(ctx context.Context, addr bluetooth.Address) (bluetooth.Device, error) {
	type result struct {
		dev bluetooth.Device
		err error
	}
	ch := make(chan result, 1)
	go func() {
		dev, err := b.radio.Connect(addr, bluetooth.ConnectionParams{})
		ch <- result{dev, err}
	}()
	err := errors.New("no answer")
	select {
	case r := <-ch:
		return r.dev, r.err
	case <-ctx.Done():
		err = ctx.Err()
	case <-time.After(b.timing.connectMax):
	}
	go func() { // it may still connect later: let go of it
		if r := <-ch; r.err == nil {
			_ = r.dev.Disconnect()
		}
	}()
	return bluetooth.Device{}, err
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
	if err != nil {
		return fmt.Errorf("discover UART service: %w", err)
	}
	if len(svcs) == 0 {
		return errors.New("the node has no UART service")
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
	b.lastStatus, b.lastHeard = t, t
	b.mu.Unlock()
}
