//go:build windows

package main

import (
	"errors"
	"fmt"
	"unsafe"

	"golang.org/x/sys/windows"
)

// enableWHP is the command that turns the Windows Hypervisor Platform on.
const enableWHP = "run 'Enable-WindowsOptionalFeature -Online -FeatureName HypervisorPlatform' in an administrator PowerShell, then restart Windows"

// checkWindowsHypervisor asks the Windows Hypervisor Platform, which smolvm runs on, whether
// a hypervisor is present. The DLL only exists once the optional feature is enabled.
func checkWindowsHypervisor() error {
	dll := windows.NewLazySystemDLL("WinHvPlatform.dll")
	if err := dll.Load(); err != nil {
		return fmt.Errorf("the Windows Hypervisor Platform is not enabled: %s", enableWHP)
	}
	proc := dll.NewProc("WHvGetCapability")
	if err := proc.Find(); err != nil {
		return fmt.Errorf("WinHvPlatform.dll has no WHvGetCapability: %w", err)
	}
	const whvCapabilityCodeHypervisorPresent = 0
	var present int32
	var written uint32
	hr, _, _ := proc.Call(whvCapabilityCodeHypervisorPresent, uintptr(unsafe.Pointer(&present)),
		unsafe.Sizeof(present), uintptr(unsafe.Pointer(&written)))
	if int32(hr) < 0 {
		return fmt.Errorf("WHvGetCapability failed with HRESULT 0x%08x", uint32(hr))
	}
	if present == 0 {
		return errors.New("no hypervisor is running: turn on virtualization (VT-x or AMD-V) in the firmware settings, and " + enableWHP)
	}
	return nil
}
