package kernel

import (
	"fmt"

	"github.com/goccy/linuxwasm2go/base"
)

// enodev is what a device probe answers when the host has no such
// device: the kernel then registers nothing for it and calls none of
// the device's other imports.
const enodev = -19

// devices is the "unkernel" import module: task switching, snapshots,
// and one group of hooks per paravirtual device. The console is the
// only device this host has so far; every other probe answers ENODEV.
type devices struct {
	k *Kernel
}

// absent reports a call into a device whose probe answered ENODEV: the
// kernel must not make it, so it is a host or kernel bug, not a guest
// error to recover from.
func absent(name string) {
	panic(fmt.Sprintf("kernel called %s of a device the host does not provide", name))
}

func (d *devices) Wasm_switch_to(m *base.Module, prev, next int64, isNew, prevDead int32) int64 {
	return d.k.tasks.switchTo(m, prev, next, isNew != 0, prevDead != 0)
}

// Wasm_dump_stacktrace fills buf with the host's view of the kernel
// stack for a kernel backtrace. This host has none to add: an empty
// string.
func (d *devices) Wasm_dump_stacktrace(m *base.Module, buf, max int64) {
	if max > 0 {
		m.Memory[uint32(buf)] = 0
	}
}

// Wasm_driver_console_size is the console's size as cols<<16 | rows, or
// 0 when the host does not know it.
func (d *devices) Wasm_driver_console_size(*base.Module) int32 { return 0 }

// The JIT of the guest CPU compiles hot guest code to wasm at run time,
// which this host compiles to native code with Config.JIT (jit.go), and
// otherwise refuses: the guest CPU then stays on its interpreter.
func (d *devices) Kw_host_jit_caps(*base.Module) int32 { return d.k.jit.caps() }
func (d *devices) Kw_host_jit_free(m *base.Module, slot int32) {
	d.k.jit.free(m, slot)
}
func (d *devices) Kw_host_jit_compile(m *base.Module, ptr, n int64, slot, flags int32) int32 {
	return d.k.jit.compile(m, ptr, n, slot)
}

// Framebuffer.
func (d *devices) Wasm_driver_fb_init(*base.Module) int64 { return enodev }
func (d *devices) Wasm_driver_fb_mode(*base.Module) int32 { absent("wasm_driver_fb_mode"); return 0 }
func (d *devices) Wasm_driver_fb_attach(*base.Module, int64, int32, int32, int32, int32) int32 {
	absent("wasm_driver_fb_attach")
	return 0
}

// Virtio transport.
func (d *devices) Wasm_driver_virtio_init(*base.Module, int32) int32 { return enodev }
func (d *devices) Wasm_driver_virtio_features(*base.Module, int32) int64 {
	absent("wasm_driver_virtio_features")
	return 0
}
func (d *devices) Wasm_driver_virtio_set_features(*base.Module, int32, int64) int32 {
	absent("wasm_driver_virtio_set_features")
	return 0
}
func (d *devices) Wasm_driver_virtio_config(*base.Module, int32, int32, int64, int32, int32) {
	absent("wasm_driver_virtio_config")
}
func (d *devices) Wasm_driver_virtio_status(*base.Module, int32, int32) {
	absent("wasm_driver_virtio_status")
}
func (d *devices) Wasm_driver_virtio_queue_max(*base.Module, int32, int32) int32 {
	absent("wasm_driver_virtio_queue_max")
	return 0
}
func (d *devices) Wasm_driver_virtio_queue_set(*base.Module, int32, int32, int32, int64, int64, int64) int32 {
	absent("wasm_driver_virtio_queue_set")
	return 0
}
func (d *devices) Wasm_driver_virtio_interrupt(*base.Module, int32) int32 {
	absent("wasm_driver_virtio_interrupt")
	return 0
}
func (d *devices) Wasm_driver_virtio_notify(*base.Module, int32, int32) {
	absent("wasm_driver_virtio_notify")
}

// Serial ports.
func (d *devices) Wasm_driver_serial_init(*base.Module) int32 { return enodev }
func (d *devices) Wasm_driver_serial_set_signals(*base.Module, int32, int32) {
	absent("wasm_driver_serial_set_signals")
}
func (d *devices) Wasm_driver_serial_status(*base.Module, int32) int32 {
	absent("wasm_driver_serial_status")
	return 0
}
func (d *devices) Wasm_driver_serial_read(*base.Module, int32, int64, int32) int32 {
	absent("wasm_driver_serial_read")
	return 0
}
func (d *devices) Wasm_driver_serial_write(*base.Module, int32, int64, int32) int32 {
	absent("wasm_driver_serial_write")
	return 0
}
func (d *devices) Wasm_driver_serial_open(*base.Module, int32) int32 {
	absent("wasm_driver_serial_open")
	return 0
}
func (d *devices) Wasm_driver_serial_close(*base.Module, int32) { absent("wasm_driver_serial_close") }
func (d *devices) Wasm_driver_serial_config(*base.Module, int32, int32, int32) {
	absent("wasm_driver_serial_config")
}

// Shared memory.
func (d *devices) Wasm_driver_shm_init(*base.Module, int32) int32 { return enodev }
func (d *devices) Wasm_driver_shm_request(*base.Module, int64, int32) int32 {
	absent("wasm_driver_shm_request")
	return 0
}
func (d *devices) Wasm_driver_shm_reply(*base.Module, int32, int32) { absent("wasm_driver_shm_reply") }
func (d *devices) Wasm_driver_shm_detach(*base.Module, int32)       { absent("wasm_driver_shm_detach") }
func (d *devices) Wasm_driver_shm_attach(*base.Module, int32, int32, int32, int64, int64, int32) {
	absent("wasm_driver_shm_attach")
}

// USB host controller.
func (d *devices) Wasm_driver_usb_init(*base.Module) int32 { return enodev }
func (d *devices) Wasm_driver_usb_port(*base.Module, int32) int32 {
	absent("wasm_driver_usb_port")
	return 0
}
func (d *devices) Wasm_driver_usb_cancel(*base.Module, int32) { absent("wasm_driver_usb_cancel") }
func (d *devices) Wasm_driver_usb_port_op(*base.Module, int32, int32) int32 {
	absent("wasm_driver_usb_port_op")
	return 0
}
func (d *devices) Wasm_driver_usb_reap(*base.Module, int64, int32) int32 {
	absent("wasm_driver_usb_reap")
	return 0
}
func (d *devices) Wasm_driver_usb_changed(*base.Module) int32 {
	absent("wasm_driver_usb_changed")
	return 0
}
func (d *devices) Wasm_driver_usb_submit(*base.Module, int64) int32 {
	absent("wasm_driver_usb_submit")
	return 0
}

// Input devices.
func (d *devices) Wasm_driver_input_init(*base.Module) int64 { return enodev }
func (d *devices) Wasm_driver_input_read(*base.Module, int64, int64) int64 {
	absent("wasm_driver_input_read")
	return 0
}
func (d *devices) Wasm_driver_input_state(*base.Module, int32) { absent("wasm_driver_input_state") }

// Camera.
func (d *devices) Wasm_driver_camera_init(*base.Module) int64 { return enodev }
func (d *devices) Wasm_driver_camera_frame(*base.Module, int64, int64, int64, int64) int64 {
	absent("wasm_driver_camera_frame")
	return 0
}
func (d *devices) Wasm_driver_camera_stream(*base.Module, int32, int32, int32, int32, int32, int32, int32) {
	absent("wasm_driver_camera_stream")
}

// Bluetooth.
func (d *devices) Wasm_driver_bt_init(*base.Module) int32 { return enodev }
func (d *devices) Wasm_driver_bt_status(*base.Module) int32 {
	absent("wasm_driver_bt_status")
	return 0
}
func (d *devices) Wasm_driver_bt_info(*base.Module, int32) int32 {
	absent("wasm_driver_bt_info")
	return 0
}
func (d *devices) Wasm_driver_bt_rx_len(*base.Module, int32) int32 {
	absent("wasm_driver_bt_rx_len")
	return 0
}
func (d *devices) Wasm_driver_bt_recv(*base.Module, int32, int64, int32) int32 {
	absent("wasm_driver_bt_recv")
	return 0
}
func (d *devices) Wasm_driver_bt_open(*base.Module, int32) int32 {
	absent("wasm_driver_bt_open")
	return 0
}
func (d *devices) Wasm_driver_bt_close(*base.Module, int32) { absent("wasm_driver_bt_close") }
func (d *devices) Wasm_driver_bt_send(*base.Module, int32, int64, int32) int32 {
	absent("wasm_driver_bt_send")
	return 0
}

// Sound.
func (d *devices) Wasm_driver_sound_init(*base.Module) int64 { return enodev }
func (d *devices) Wasm_driver_sound_capture_event(*base.Module, int32, int32, int32, int32) {
	absent("wasm_driver_sound_capture_event")
}
func (d *devices) Wasm_driver_sound_event(*base.Module, int32, int32, int32, int32) {
	absent("wasm_driver_sound_event")
}
func (d *devices) Wasm_driver_sound_read(*base.Module, int64, int64) int64 {
	absent("wasm_driver_sound_read")
	return 0
}
func (d *devices) Wasm_driver_sound_write(*base.Module, int64, int64) int64 {
	absent("wasm_driver_sound_write")
	return 0
}
