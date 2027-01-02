//go:build windows

package main

import (
	"errors"
	"runtime"
	"syscall"
	"unsafe"
)

// docInfo1 mirrors DOC_INFO_1W.
type docInfo1 struct {
	DocName    *uint16
	OutputFile *uint16
	Datatype   *uint16
}

// winSpooler sends the job bytes to the Windows print queue through
// winspool.drv.
type winSpooler struct{}

func (winSpooler) Spool(queue, docName, dataType string, data []byte) error {
	h, err := openPrinter(queue)
	if err != nil {
		return err
	}
	defer closePrinter(h)
	api, err := loadWinspool()
	if err != nil {
		return err
	}

	docNamePtr, err := syscall.UTF16PtrFromString(docName)
	if err != nil {
		return errors.New("document name is not valid")
	}
	dataTypePtr, err := syscall.UTF16PtrFromString(dataType)
	if err != nil {
		return errors.New("data type is not valid")
	}
	info := docInfo1{
		DocName:    docNamePtr,
		OutputFile: nil,
		Datatype:   dataTypePtr,
	}

	r1, _, e1 := api.startDocPrinterW.Call(
		uintptr(h),
		1,
		uintptr(unsafe.Pointer(&info)),
	)
	runtime.KeepAlive(info)
	runtime.KeepAlive(docNamePtr)
	runtime.KeepAlive(dataTypePtr)
	if r1 == 0 {
		return winspoolError("start document", e1)
	}
	docStarted := true
	defer func() {
		if docStarted {
			api.endDocPrinter.Call(uintptr(h))
		}
	}()

	r1, _, e1 = api.startPagePrinter.Call(uintptr(h))
	if r1 == 0 {
		return winspoolError("start page", e1)
	}
	pageStarted := true
	defer func() {
		if pageStarted {
			api.endPagePrinter.Call(uintptr(h))
		}
	}()

	const chunkSize = 1 << 20
	written := 0
	for written < len(data) {
		n := len(data) - written
		if n > chunkSize {
			n = chunkSize
		}
		var wrote uint32
		r1, _, e1 = api.writePrinter.Call(
			uintptr(h),
			uintptr(unsafe.Pointer(&data[written])),
			uintptr(n),
			uintptr(unsafe.Pointer(&wrote)),
		)
		runtime.KeepAlive(data)
		if r1 == 0 {
			return winspoolError("write document", e1)
		}
		if wrote == 0 {
			return errors.New("write document made no progress")
		}
		written += int(wrote)
	}

	if r1, _, e1 = api.endPagePrinter.Call(uintptr(h)); r1 == 0 {
		pageStarted = false
		return winspoolError("end page", e1)
	}
	pageStarted = false
	if r1, _, e1 = api.endDocPrinter.Call(uintptr(h)); r1 == 0 {
		docStarted = false
		return winspoolError("end document", e1)
	}
	docStarted = false
	return nil
}
