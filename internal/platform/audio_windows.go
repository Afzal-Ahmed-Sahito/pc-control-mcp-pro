//go:build windows

package platform

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"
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
func (b *windowsBackend) AudioMixer(ctx context.Context, req AudioMixerRequest) (*AudioMixerState, error) {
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
	var matchedPIDs []uint32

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
						matchedPIDs = append(matchedPIDs, pid)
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

	if targetApp && action == "set_volume" && len(matchedPIDs) > 0 {
		if err := setAppSessionVolume(ctx, matchedPIDs, req.Volume); err != nil {
			return nil, fmt.Errorf("set per-app volume: %w", err)
		}
		// Refresh session volumes in the returned snapshot so callers see the exact updated percentage.
		pidSet := make(map[uint32]struct{}, len(matchedPIDs))
		for _, p := range matchedPIDs {
			pidSet[p] = struct{}{}
		}
		for i := range sessions {
			if _, ok := pidSet[sessions[i].PID]; ok {
				sessions[i].Volume = req.Volume
			}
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

const setAppVolumePS = `
$ErrorActionPreference = 'Stop'
$pids = @($env:PC_AUDIO_PIDS.Split(',') | Where-Object { $_ -match '^\d+$' } | ForEach-Object { [uint32]$_ })
$level = [single]([double]$env:PC_AUDIO_VOL / 100.0)
if ($level -lt 0.0) { $level = 0.0 }
if ($level -gt 1.0) { $level = 1.0 }

Add-Type -TypeDefinition @'
using System;
using System.Runtime.InteropServices;

public static class PcAudioVol {
    [ComImport, Guid("BCDE0395-E52F-467C-8E3D-C4579291692E")]
    private class MMDeviceEnumerator {}

    [Guid("A95664D2-9614-4F35-A746-DE8DB63617E6"), InterfaceType(ComInterfaceType.InterfaceIsIUnknown)]
    private interface IMMDeviceEnumerator {
        int NotImpl1();
        [PreserveSig] int GetDefaultAudioEndpoint(int dataFlow, int role, out IMMDevice ppDevice);
    }

    [Guid("D666063F-1587-4E43-81F1-B948E807363F"), InterfaceType(ComInterfaceType.InterfaceIsIUnknown)]
    private interface IMMDevice {
        [PreserveSig] int Activate(ref Guid iid, int dwClsCtx, IntPtr pActivationParams, [MarshalAs(UnmanagedType.IUnknown)] out object ppInterface);
    }

    [Guid("77AA99A0-1BD6-484F-8BC7-2C654C9A9B6F"), InterfaceType(ComInterfaceType.InterfaceIsIUnknown)]
    private interface IAudioSessionManager2 {
        int NotImpl1(); int NotImpl2();
        [PreserveSig] int GetSessionEnumerator(out IAudioSessionEnumerator SessionEnum);
    }

    [Guid("E2F5BB11-0570-40CA-ACDD-3AA01277DEE8"), InterfaceType(ComInterfaceType.InterfaceIsIUnknown)]
    private interface IAudioSessionEnumerator {
        [PreserveSig] int GetCount(out int SessionCount);
        [PreserveSig] int GetSession(int SessionCount, out IAudioSessionControl Session);
    }

    [Guid("F4B1A599-7266-4319-A8CA-E70ACB11E8CD"), InterfaceType(ComInterfaceType.InterfaceIsIUnknown)]
    private interface IAudioSessionControl {}

    [Guid("bfb7ff88-7239-4fc9-8fa2-07c950be9c6d"), InterfaceType(ComInterfaceType.InterfaceIsIUnknown)]
    private interface IAudioSessionControl2 {
        int N1(); int N2(); int N3(); int N4(); int N5(); int N6(); int N7(); int N8(); int N9();
        int N10(); int N11();
        [PreserveSig] int GetProcessId(out uint pRetVal);
    }

    [Guid("87CE5498-68D6-44E5-9215-6DA47EF883D8"), InterfaceType(ComInterfaceType.InterfaceIsIUnknown)]
    private interface ISimpleAudioVolume {
        [PreserveSig] int SetMasterVolume(float fLevel, ref Guid EventContext);
    }

    public static int SetForPids(uint[] targetPids, float level) {
        var enumObj = (IMMDeviceEnumerator)(new MMDeviceEnumerator());
        IMMDevice dev;
        Marshal.ThrowExceptionForHR(enumObj.GetDefaultAudioEndpoint(0, 1, out dev));
        Guid iid = typeof(IAudioSessionManager2).GUID;
        object mgrObj;
        Marshal.ThrowExceptionForHR(dev.Activate(ref iid, 23, IntPtr.Zero, out mgrObj));
        var mgr = (IAudioSessionManager2)mgrObj;
        IAudioSessionEnumerator sessEnum;
        Marshal.ThrowExceptionForHR(mgr.GetSessionEnumerator(out sessEnum));
        int count;
        Marshal.ThrowExceptionForHR(sessEnum.GetCount(out count));
        int updated = 0;
        Guid ctx = Guid.Empty;
        for (int i = 0; i < count; i++) {
            IAudioSessionControl ctl;
            if (sessEnum.GetSession(i, out ctl) != 0 || ctl == null) continue;
            var ctl2 = ctl as IAudioSessionControl2;
            var sav = ctl as ISimpleAudioVolume;
            if (ctl2 == null || sav == null) continue;
            uint pid;
            if (ctl2.GetProcessId(out pid) != 0) continue;
            if (Array.IndexOf(targetPids, pid) >= 0) {
                Marshal.ThrowExceptionForHR(sav.SetMasterVolume(level, ref ctx));
                updated++;
            }
        }
        return updated;
    }
}
'@

[void][PcAudioVol]::SetForPids($pids, $level)
`

func setAppSessionVolume(ctx context.Context, pids []uint32, volumePct int) error {
	if len(pids) == 0 {
		return nil
	}
	parts := make([]string, len(pids))
	for i, p := range pids {
		parts[i] = strconv.FormatUint(uint64(p), 10)
	}
	cmdCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	cmd := newHiddenPowerShellCommand(cmdCtx, setAppVolumePS)
	env := make([]string, 0, len(os.Environ())+2)
	for _, kv := range os.Environ() {
		k, _, _ := strings.Cut(kv, "=")
		if strings.EqualFold(k, "PC_AUDIO_PIDS") || strings.EqualFold(k, "PC_AUDIO_VOL") {
			continue
		}
		env = append(env, kv)
	}
	env = append(env,
		"PC_AUDIO_PIDS="+strings.Join(parts, ","),
		fmt.Sprintf("PC_AUDIO_VOL=%d", volumePct),
	)
	cmd.Env = env
	if out, err := cmd.CombinedOutput(); err != nil {
		msg := strings.TrimSpace(string(out))
		if msg != "" {
			return fmt.Errorf("%w: %s", err, msg)
		}
		return err
	}
	return nil
}
