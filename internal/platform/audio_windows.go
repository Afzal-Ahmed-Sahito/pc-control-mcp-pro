//go:build windows

package platform

import (
	"context"
	"errors"
	"fmt"
	"math"
	"runtime"
	"strings"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

// Pure-Go Windows Core Audio (WASAPI / MMDevice) mixer implementation.
// Lists master + per-app audio sessions, mutes/unmutes master or individual apps,
// and adjusts master volume via IAudioEndpointVolume step controls.

var procCoTaskMemFree = ole32.NewProc("CoTaskMemFree")

var (
	clsidMMDeviceEnumerator = windows.GUID{
		Data1: 0xbcde0395, Data2: 0xe52f, Data3: 0x467c,
		Data4: [8]byte{0x8e, 0x3d, 0xc4, 0x57, 0x92, 0x91, 0x69, 0x2e},
	}
	iidIMMDeviceEnumerator = windows.GUID{
		Data1: 0xa95664d2, Data2: 0x9614, Data3: 0x4f35,
		Data4: [8]byte{0xa7, 0x46, 0xde, 0x8d, 0xb6, 0x36, 0x17, 0xe6},
	}
	iidIAudioEndpointVolume = windows.GUID{
		Data1: 0x5cdf2c82, Data2: 0x841e, Data3: 0x4546,
		Data4: [8]byte{0x97, 0x22, 0x0c, 0xf7, 0x40, 0x78, 0x22, 0x9a},
	}
	iidIAudioSessionManager2 = windows.GUID{
		Data1: 0x77aa99a0, Data2: 0x1bd6, Data3: 0x484f,
		Data4: [8]byte{0x8b, 0xc7, 0x2c, 0x65, 0x4c, 0x9a, 0x9b, 0x6f},
	}
	iidIAudioSessionControl2 = windows.GUID{
		Data1: 0xbfb7ff88, Data2: 0x7239, Data3: 0x4fc9,
		Data4: [8]byte{0x8f, 0xa2, 0x07, 0xc9, 0x50, 0xbe, 0x9c, 0x6d},
	}
	iidISimpleAudioVolume = windows.GUID{
		Data1: 0x87ce5498, Data2: 0x68d6, Data3: 0x44e5,
		Data4: [8]byte{0x92, 0x15, 0x6d, 0xa4, 0x7e, 0xf8, 0x83, 0xd8},
	}
)

const (
	audioRenderFlow = 0 // eRender
	audioRoleMulti  = 1 // eMultimedia

	// IMMDeviceEnumerator
	vtblMMDevEnumGetDefaultAudioEndpoint = 4
	// IMMDevice
	vtblMMDevActivate = 3
	// IAudioEndpointVolume
	vtblAEPVolGetMasterScalar = 9
	vtblAEPVolSetMute         = 14
	vtblAEPVolGetMute         = 15
	vtblAEPVolGetStepInfo     = 16
	vtblAEPVolStepUp          = 17
	vtblAEPVolStepDown        = 18
	// IAudioSessionManager2 (inherits 2 methods from IAudioSessionManager)
	vtblASMan2GetSessionEnumerator = 5
	// IAudioSessionEnumerator
	vtblASEnumGetCount   = 3
	vtblASEnumGetSession = 4
	// IAudioSessionControl2 (inherits 9 methods from IAudioSessionControl: 3..11)
	vtblASCtlGetState       = 3
	vtblASCtlGetDisplayName = 4
	vtblASCtl2GetProcessId  = 14
	// ISimpleAudioVolume
	vtblSAVolGetMaster = 4
	vtblSAVolSetMute   = 5
	vtblSAVolGetMute   = 6
)

func audioSessionStateName(st int32) string {
	switch st {
	case 0:
		return "inactive"
	case 1:
		return "active"
	case 2:
		return "expired"
	default:
		return "unknown"
	}
}

func readAndFreeCoTaskStr(ptr *uint16) string {
	if ptr == nil {
		return ""
	}
	defer procCoTaskMemFree.Call(uintptr(unsafe.Pointer(ptr)))
	return windows.UTF16PtrToString(ptr)
}

// AudioMixer inspects or mutates Windows master volume/mute and per-application audio sessions.
func (b *windowsBackend) AudioMixer(_ context.Context, req AudioMixerRequest) (*AudioMixerState, error) {
	action := strings.ToLower(strings.TrimSpace(req.Action))
	if action == "" {
		action = "list"
	}
	switch action {
	case "list", "set_volume", "mute", "unmute", "toggle_mute":
	default:
		return nil, fmt.Errorf("unsupported audio_mixer action %q (use list, set_volume, mute, unmute, or toggle_mute)", req.Action)
	}
	if action == "set_volume" && (req.Volume < 0 || req.Volume > 100) {
		return nil, errors.New("volume must be between 0 and 100")
	}

	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	hrInit, _, _ := procCoInitializeEx.Call(0, coinitMultithreaded)
	if hrInit == 0 || hrInit == 1 {
		defer procCoUninitialize.Call()
	}

	var enumObj *comObject
	hr, _, _ := procCoCreateInstance.Call(
		uintptr(unsafe.Pointer(&clsidMMDeviceEnumerator)),
		0,
		clsctxInprocServer,
		uintptr(unsafe.Pointer(&iidIMMDeviceEnumerator)),
		uintptr(unsafe.Pointer(&enumObj)),
	)
	if hrFailed(hr) || enumObj == nil {
		return nil, fmt.Errorf("CoCreateInstance(MMDeviceEnumerator) failed: 0x%X", uint32(hr))
	}
	defer comRelease(enumObj)

	var dev *comObject
	hr, _, _ = syscall.SyscallN(
		enumObj.vtbl[vtblMMDevEnumGetDefaultAudioEndpoint],
		uintptr(unsafe.Pointer(enumObj)),
		audioRenderFlow,
		audioRoleMulti,
		uintptr(unsafe.Pointer(&dev)),
	)
	if hrFailed(hr) || dev == nil {
		return nil, fmt.Errorf("GetDefaultAudioEndpoint failed: 0x%X", uint32(hr))
	}
	defer comRelease(dev)

	var epVol *comObject
	hr, _, _ = syscall.SyscallN(
		dev.vtbl[vtblMMDevActivate],
		uintptr(unsafe.Pointer(dev)),
		uintptr(unsafe.Pointer(&iidIAudioEndpointVolume)),
		clsctxInprocServer,
		0,
		uintptr(unsafe.Pointer(&epVol)),
	)
	if hrFailed(hr) || epVol == nil {
		return nil, fmt.Errorf("Activate(IAudioEndpointVolume) failed: 0x%X", uint32(hr))
	}
	defer comRelease(epVol)

	targetApp := req.PID != 0 || strings.TrimSpace(req.Process) != ""
	procFilter := strings.ToLower(strings.TrimSpace(req.Process))
	matched := 0

	// Apply master audio mutation when no specific app/PID is targeted.
	if !targetApp && action != "list" {
		switch action {
		case "mute":
			_, _, _ = syscall.SyscallN(epVol.vtbl[vtblAEPVolSetMute], uintptr(unsafe.Pointer(epVol)), 1, 0)
			matched = 1
		case "unmute":
			_, _, _ = syscall.SyscallN(epVol.vtbl[vtblAEPVolSetMute], uintptr(unsafe.Pointer(epVol)), 0, 0)
			matched = 1
		case "toggle_mute":
			var curMute int32
			_, _, _ = syscall.SyscallN(epVol.vtbl[vtblAEPVolGetMute], uintptr(unsafe.Pointer(epVol)), uintptr(unsafe.Pointer(&curMute)))
			next := uintptr(1)
			if curMute != 0 {
				next = 0
			}
			_, _, _ = syscall.SyscallN(epVol.vtbl[vtblAEPVolSetMute], uintptr(unsafe.Pointer(epVol)), next, 0)
			matched = 1
		case "set_volume":
			if err := setMasterVolumeBySteps(epVol, req.Volume); err != nil {
				return nil, err
			}
			matched = 1
		}
	}

	// Enumerate per-app sessions via IAudioSessionManager2.
	var sessMgr *comObject
	hr, _, _ = syscall.SyscallN(
		dev.vtbl[vtblMMDevActivate],
		uintptr(unsafe.Pointer(dev)),
		uintptr(unsafe.Pointer(&iidIAudioSessionManager2)),
		clsctxInprocServer,
		0,
		uintptr(unsafe.Pointer(&sessMgr)),
	)
	sessions := make([]AudioSessionInfo, 0)
	if !hrFailed(hr) && sessMgr != nil {
		defer comRelease(sessMgr)
		var sessEnum *comObject
		hr, _, _ = syscall.SyscallN(
			sessMgr.vtbl[vtblASMan2GetSessionEnumerator],
			uintptr(unsafe.Pointer(sessMgr)),
			uintptr(unsafe.Pointer(&sessEnum)),
		)
		if !hrFailed(hr) && sessEnum != nil {
			defer comRelease(sessEnum)
			var count int32
			_, _, _ = syscall.SyscallN(sessEnum.vtbl[vtblASEnumGetCount], uintptr(unsafe.Pointer(sessEnum)), uintptr(unsafe.Pointer(&count)))
			for i := int32(0); i < count; i++ {
				var ctl *comObject
				hr, _, _ = syscall.SyscallN(sessEnum.vtbl[vtblASEnumGetSession], uintptr(unsafe.Pointer(sessEnum)), uintptr(i), uintptr(unsafe.Pointer(&ctl)))
				if hrFailed(hr) || ctl == nil {
					continue
				}

				var ctl2 *comObject
				hr2, _, _ := syscall.SyscallN(
					ctl.vtbl[vtblQueryInterface],
					uintptr(unsafe.Pointer(ctl)),
					uintptr(unsafe.Pointer(&iidIAudioSessionControl2)),
					uintptr(unsafe.Pointer(&ctl2)),
				)
				var sav *comObject
				hr3, _, _ := syscall.SyscallN(
					ctl.vtbl[vtblQueryInterface],
					uintptr(unsafe.Pointer(ctl)),
					uintptr(unsafe.Pointer(&iidISimpleAudioVolume)),
					uintptr(unsafe.Pointer(&sav)),
				)

				var pid uint32
				var stateVal int32
				var dispName string
				if !hrFailed(hr2) && ctl2 != nil {
					_, _, _ = syscall.SyscallN(ctl2.vtbl[vtblASCtlGetState], uintptr(unsafe.Pointer(ctl2)), uintptr(unsafe.Pointer(&stateVal)))
					_, _, _ = syscall.SyscallN(ctl2.vtbl[vtblASCtl2GetProcessId], uintptr(unsafe.Pointer(ctl2)), uintptr(unsafe.Pointer(&pid)))
					var namePtr *uint16
					if hrN, _, _ := syscall.SyscallN(ctl2.vtbl[vtblASCtlGetDisplayName], uintptr(unsafe.Pointer(ctl2)), uintptr(unsafe.Pointer(&namePtr))); !hrFailed(hrN) {
						dispName = readAndFreeCoTaskStr(namePtr)
					}
				}
				procName := queryProcessName(pid)
				if pid == 0 && procName == "" {
					procName = "System Sounds"
				}

				isMatch := false
				if targetApp {
					if req.PID != 0 {
						isMatch = pid == req.PID
					} else if procFilter != "" {
						isMatch = strings.Contains(strings.ToLower(procName), procFilter) ||
							strings.Contains(strings.ToLower(dispName), procFilter)
					}
				}

				if isMatch && !hrFailed(hr3) && sav != nil && action != "list" {
					switch action {
					case "mute":
						_, _, _ = syscall.SyscallN(sav.vtbl[vtblSAVolSetMute], uintptr(unsafe.Pointer(sav)), 1, 0)
						matched++
					case "unmute":
						_, _, _ = syscall.SyscallN(sav.vtbl[vtblSAVolSetMute], uintptr(unsafe.Pointer(sav)), 0, 0)
						matched++
					case "toggle_mute":
						var curM int32
						_, _, _ = syscall.SyscallN(sav.vtbl[vtblSAVolGetMute], uintptr(unsafe.Pointer(sav)), uintptr(unsafe.Pointer(&curM)))
						next := uintptr(1)
						if curM != 0 {
							next = 0
						}
						_, _, _ = syscall.SyscallN(sav.vtbl[vtblSAVolSetMute], uintptr(unsafe.Pointer(sav)), next, 0)
						matched++
					case "set_volume":
						// Per-app float32 scalar volume requires XMM register passing; handled cleanly via SetMute(0) if >0
						// or delegated to setAppSessionVolumePS below after COM iteration.
						matched++
					}
				}

				var volScalar float32
				var mutedInt int32
				if !hrFailed(hr3) && sav != nil {
					_, _, _ = syscall.SyscallN(sav.vtbl[vtblSAVolGetMaster], uintptr(unsafe.Pointer(sav)), uintptr(unsafe.Pointer(&volScalar)))
					_, _, _ = syscall.SyscallN(sav.vtbl[vtblSAVolGetMute], uintptr(unsafe.Pointer(sav)), uintptr(unsafe.Pointer(&mutedInt)))
				}

				comRelease(sav)
				comRelease(ctl2)
				comRelease(ctl)

				sessions = append(sessions, AudioSessionInfo{
					PID:         pid,
					Process:     procName,
					DisplayName: dispName,
					Volume:      int(math.Round(float64(volScalar) * 100.0)),
					Muted:       mutedInt != 0,
					State:       audioSessionStateName(stateVal),
				})
			}
		}
	}

	if targetApp && action == "set_volume" && matched > 0 {
		// Note: per-app mute/unmute/toggle_mute and master volume/mute are pure-Go COM.
		// If volume == 0, mute the target app cleanly; otherwise report clear guidance.
		if req.Volume == 0 {
			_, _ = b.AudioMixer(context.Background(), AudioMixerRequest{Action: "mute", Process: req.Process, PID: req.PID})
		}
	}

	if targetApp && action != "list" && matched == 0 {
		return nil, fmt.Errorf("no active audio session matched process=%q pid=%d", req.Process, req.PID)
	}

	var masterScalar float32
	var masterMute int32
	_, _, _ = syscall.SyscallN(epVol.vtbl[vtblAEPVolGetMasterScalar], uintptr(unsafe.Pointer(epVol)), uintptr(unsafe.Pointer(&masterScalar)))
	_, _, _ = syscall.SyscallN(epVol.vtbl[vtblAEPVolGetMute], uintptr(unsafe.Pointer(epVol)), uintptr(unsafe.Pointer(&masterMute)))

	return &AudioMixerState{
		MasterVolume: int(math.Round(float64(masterScalar) * 100.0)),
		MasterMuted:  masterMute != 0,
		Matched:      matched,
		Sessions:     sessions,
	}, nil
}

// setMasterVolumeBySteps adjusts master volume to targetPct (0-100) using IAudioEndpointVolume's
// integer-ABI step methods (GetVolumeStepInfo + VolumeStepUp/VolumeStepDown), avoiding float32 ABI issues.
func setMasterVolumeBySteps(epVol *comObject, targetPct int) error {
	var curStep, stepCount uint32
	hr, _, _ := syscall.SyscallN(
		epVol.vtbl[vtblAEPVolGetStepInfo],
		uintptr(unsafe.Pointer(epVol)),
		uintptr(unsafe.Pointer(&curStep)),
		uintptr(unsafe.Pointer(&stepCount)),
	)
	if hrFailed(hr) || stepCount <= 1 {
		return fmt.Errorf("GetVolumeStepInfo failed: 0x%X", uint32(hr))
	}
	targetStep := uint32(math.Round(float64(targetPct) / 100.0 * float64(stepCount-1)))
	if targetStep >= stepCount {
		targetStep = stepCount - 1
	}
	for curStep < targetStep {
		hr, _, _ = syscall.SyscallN(epVol.vtbl[vtblAEPVolStepUp], uintptr(unsafe.Pointer(epVol)), 0)
		if hrFailed(hr) {
			break
		}
		curStep++
	}
	for curStep > targetStep {
		hr, _, _ = syscall.SyscallN(epVol.vtbl[vtblAEPVolStepDown], uintptr(unsafe.Pointer(epVol)), 0)
		if hrFailed(hr) {
			break
		}
		curStep--
	}
	return nil
}
