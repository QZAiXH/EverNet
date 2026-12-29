package meshtun

import (
	"context"
	"io"
	"os/exec"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// All calls stay inside the helper. The pinned Wintun API owns ring pointers
// until ReleaseReceivePacket or SendPacket; never expose them to the desktop.
type device struct {
	owner                            string
	network                          *exec.Cmd
	lease                            io.WriteCloser
	stopNetwork                      context.CancelFunc
	ctx                              context.Context
	dll                              *windows.DLL
	adapter, session                 uintptr
	wait                             windows.Handle
	receive, release, allocate, send *windows.Proc
}

var moveMemory = windows.NewLazySystemDLL("ntdll.dll").NewProc("RtlMoveMemory")

func configure(ctx context.Context) (*device, bool, error) {
	emit := diagnostics(ctx)
	dll, err := loadWintun(emit)
	if err != nil {
		return nil, false, err
	}
	start := time.Now()
	d := &device{ctx: ctx, dll: dll}
	// Return partially initialized devices to the service for checked rollback.
	name, _ := windows.UTF16PtrFromString("EverNet")
	guid, _ := windows.GUIDFromString("{D71523B5-BAC1-457C-B0E9-AF012BD3E6ED}")
	d.adapter, _, err = dll.MustFindProc("WintunCreateAdapter").Call(uintptr(unsafe.Pointer(name)), uintptr(unsafe.Pointer(name)), uintptr(unsafe.Pointer(&guid)))
	if d.adapter == 0 {
		emit.result("device", start, err)
		return d, false, ErrDevice
	}
	d.session, _, err = dll.MustFindProc("WintunStartSession").Call(d.adapter, 4<<20)
	if d.session == 0 {
		emit.result("device", start, err)
		return d, false, ErrDevice
	}
	event, _, _ := dll.MustFindProc("WintunGetReadWaitEvent").Call(d.session)
	d.wait = windows.Handle(event)
	d.receive = dll.MustFindProc("WintunReceivePacket")
	d.release = dll.MustFindProc("WintunReleaseReceivePacket")
	d.allocate = dll.MustFindProc("WintunAllocateSendPacket")
	d.send = dll.MustFindProc("WintunSendPacket")
	var luid uint64
	dll.MustFindProc("WintunGetAdapterLUID").Call(d.adapter, uintptr(unsafe.Pointer(&luid)))
	var index uint32
	result, _, _ := windows.NewLazySystemDLL("iphlpapi.dll").NewProc("ConvertInterfaceLuidToIndex").Call(uintptr(unsafe.Pointer(&luid)), uintptr(unsafe.Pointer(&index)))
	if result != 0 || index == 0 {
		emit.result("device", start, ErrSetup)
		return d, false, ErrSetup
	}
	emit.result("device", start, nil)
	dns, err := d.configureNetwork(index)
	if err != nil || ctx.Err() != nil {
		return d, false, ErrSetup
	}

	return d, dns, nil
}

func (d *device) Close() error {
	start := time.Now()
	if d.session != 0 {
		d.dll.MustFindProc("WintunEndSession").Call(d.session)
	}
	if d.adapter != 0 {
		d.dll.MustFindProc("WintunCloseAdapter").Call(d.adapter)
		diagnostics(d.ctx).result("route_rollback", start, nil)
	}
	d.dll.Release()
	return d.releaseNetwork()
}

func (d *device) Read(b []byte) (int, error) {
	for d.ctx.Err() == nil {
		var n uint32
		ptr, _, err := d.receive.Call(d.session, uintptr(unsafe.Pointer(&n)))
		if ptr != 0 {
			if n > uint32(len(b)) {
				d.release.Call(d.session, ptr)
				return 0, ErrDevice
			}
			moveMemory.Call(uintptr(unsafe.Pointer(&b[0])), ptr, uintptr(n))
			d.release.Call(d.session, ptr)
			return int(n), nil
		}
		if err != windows.ERROR_NO_MORE_ITEMS {
			return 0, ErrDevice
		}
		if _, err := windows.WaitForSingleObject(d.wait, 50); err != nil {
			return 0, ErrDevice
		}
	}
	return 0, d.ctx.Err()
}

func (d *device) Write(b []byte) (int, error) {
	if err := d.ctx.Err(); err != nil {
		return 0, err
	}
	ptr, _, err := d.allocate.Call(d.session, uintptr(len(b)))
	if ptr == 0 {
		if err == windows.ERROR_BUFFER_OVERFLOW {
			return len(b), nil
		} // drop on congestion
		return 0, ErrDevice
	}
	moveMemory.Call(ptr, uintptr(unsafe.Pointer(&b[0])), uintptr(len(b)))
	d.send.Call(d.session, ptr)
	return len(b), nil
}
