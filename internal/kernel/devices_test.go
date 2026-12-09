package kernel

import (
	"testing"

	"github.com/goccy/linuxwasm2go/base"
)

// The host provides no framebuffer, virtio transport, serial port,
// shared memory, USB controller, input device, camera, Bluetooth or
// sound: each probe answers ENODEV, after which the kernel calls nothing
// else of the device.
func TestProbesOfAbsentDevicesAnswerENODEV(t *testing.T) {
	d := &devices{}
	for name, probe := range map[string]func() int64{
		"framebuffer": func() int64 { return d.Wasm_driver_fb_init(nil) },
		"virtio":      func() int64 { return int64(d.Wasm_driver_virtio_init(nil, 0)) },
		"serial":      func() int64 { return int64(d.Wasm_driver_serial_init(nil)) },
		"shm":         func() int64 { return int64(d.Wasm_driver_shm_init(nil, 0)) },
		"usb":         func() int64 { return int64(d.Wasm_driver_usb_init(nil)) },
		"input":       func() int64 { return d.Wasm_driver_input_init(nil) },
		"camera":      func() int64 { return d.Wasm_driver_camera_init(nil) },
		"bluetooth":   func() int64 { return int64(d.Wasm_driver_bt_init(nil)) },
		"sound":       func() int64 { return d.Wasm_driver_sound_init(nil) },
	} {
		if got := probe(); got != enodev {
			t.Errorf("the %s probe answers %d, want ENODEV (%d)", name, got, enodev)
		}
	}
}

// A call into a device whose probe answered ENODEV is a host or kernel
// bug, not a guest error: it panics, naming the import the kernel
// called.
func TestCallsIntoAbsentDevicesPanicNamingTheImport(t *testing.T) {
	d := &devices{}
	for name, call := range map[string]func(){
		"wasm_driver_fb_mode":             func() { d.Wasm_driver_fb_mode(nil) },
		"wasm_driver_fb_attach":           func() { d.Wasm_driver_fb_attach(nil, 0, 0, 0, 0, 0) },
		"wasm_driver_virtio_features":     func() { d.Wasm_driver_virtio_features(nil, 0) },
		"wasm_driver_virtio_set_features": func() { d.Wasm_driver_virtio_set_features(nil, 0, 0) },
		"wasm_driver_virtio_config":       func() { d.Wasm_driver_virtio_config(nil, 0, 0, 0, 0, 0) },
		"wasm_driver_virtio_status":       func() { d.Wasm_driver_virtio_status(nil, 0, 0) },
		"wasm_driver_virtio_queue_max":    func() { d.Wasm_driver_virtio_queue_max(nil, 0, 0) },
		"wasm_driver_virtio_queue_set":    func() { d.Wasm_driver_virtio_queue_set(nil, 0, 0, 0, 0, 0, 0) },
		"wasm_driver_virtio_interrupt":    func() { d.Wasm_driver_virtio_interrupt(nil, 0) },
		"wasm_driver_virtio_notify":       func() { d.Wasm_driver_virtio_notify(nil, 0, 0) },
		"wasm_driver_serial_set_signals":  func() { d.Wasm_driver_serial_set_signals(nil, 0, 0) },
		"wasm_driver_serial_status":       func() { d.Wasm_driver_serial_status(nil, 0) },
		"wasm_driver_serial_read":         func() { d.Wasm_driver_serial_read(nil, 0, 0, 0) },
		"wasm_driver_serial_write":        func() { d.Wasm_driver_serial_write(nil, 0, 0, 0) },
		"wasm_driver_serial_open":         func() { d.Wasm_driver_serial_open(nil, 0) },
		"wasm_driver_serial_close":        func() { d.Wasm_driver_serial_close(nil, 0) },
		"wasm_driver_serial_config":       func() { d.Wasm_driver_serial_config(nil, 0, 0, 0) },
		"wasm_driver_shm_request":         func() { d.Wasm_driver_shm_request(nil, 0, 0) },
		"wasm_driver_shm_reply":           func() { d.Wasm_driver_shm_reply(nil, 0, 0) },
		"wasm_driver_shm_detach":          func() { d.Wasm_driver_shm_detach(nil, 0) },
		"wasm_driver_shm_attach":          func() { d.Wasm_driver_shm_attach(nil, 0, 0, 0, 0, 0, 0) },
		"wasm_driver_usb_port":            func() { d.Wasm_driver_usb_port(nil, 0) },
		"wasm_driver_usb_cancel":          func() { d.Wasm_driver_usb_cancel(nil, 0) },
		"wasm_driver_usb_port_op":         func() { d.Wasm_driver_usb_port_op(nil, 0, 0) },
		"wasm_driver_usb_reap":            func() { d.Wasm_driver_usb_reap(nil, 0, 0) },
		"wasm_driver_usb_changed":         func() { d.Wasm_driver_usb_changed(nil) },
		"wasm_driver_usb_submit":          func() { d.Wasm_driver_usb_submit(nil, 0) },
		"wasm_driver_input_read":          func() { d.Wasm_driver_input_read(nil, 0, 0) },
		"wasm_driver_input_state":         func() { d.Wasm_driver_input_state(nil, 0) },
		"wasm_driver_camera_frame":        func() { d.Wasm_driver_camera_frame(nil, 0, 0, 0, 0) },
		"wasm_driver_camera_stream":       func() { d.Wasm_driver_camera_stream(nil, 0, 0, 0, 0, 0, 0, 0) },
		"wasm_driver_bt_status":           func() { d.Wasm_driver_bt_status(nil) },
		"wasm_driver_bt_info":             func() { d.Wasm_driver_bt_info(nil, 0) },
		"wasm_driver_bt_rx_len":           func() { d.Wasm_driver_bt_rx_len(nil, 0) },
		"wasm_driver_bt_recv":             func() { d.Wasm_driver_bt_recv(nil, 0, 0, 0) },
		"wasm_driver_bt_open":             func() { d.Wasm_driver_bt_open(nil, 0) },
		"wasm_driver_bt_close":            func() { d.Wasm_driver_bt_close(nil, 0) },
		"wasm_driver_bt_send":             func() { d.Wasm_driver_bt_send(nil, 0, 0, 0) },
		"wasm_driver_sound_capture_event": func() { d.Wasm_driver_sound_capture_event(nil, 0, 0, 0, 0) },
		"wasm_driver_sound_event":         func() { d.Wasm_driver_sound_event(nil, 0, 0, 0, 0) },
		"wasm_driver_sound_read":          func() { d.Wasm_driver_sound_read(nil, 0, 0) },
		"wasm_driver_sound_write":         func() { d.Wasm_driver_sound_write(nil, 0, 0) },
	} {
		got := func() (r any) {
			defer func() { r = recover() }()
			call()
			return nil
		}()
		// The panic's text is the subject here: it is the kernel's
		// trap, which tells a person what the kernel called.
		if want := "kernel called " + name + " of a device the host does not provide"; got != want {
			t.Errorf("%s: panic %v, want %q", name, got, want)
		}
	}
}

// The host adds nothing to a kernel backtrace: the buffer it is given
// holds an empty string, and a buffer of no room is left alone.
func TestHostAddsNothingToABacktrace(t *testing.T) {
	m := &base.Module{Memory: []byte("xxxx")}
	d := &devices{}
	d.Wasm_dump_stacktrace(m, 2, 0)
	if string(m.Memory) != "xxxx" {
		t.Errorf("a buffer of no room became %q", m.Memory)
	}
	d.Wasm_dump_stacktrace(m, 2, 2)
	if string(m.Memory) != "xx\x00x" {
		t.Errorf("the buffer holds %q, want an empty string at 2", m.Memory)
	}
}
