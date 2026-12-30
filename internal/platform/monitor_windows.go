//go:build windows

package platform

import (
	"context"
	"encoding/binary"
	"fmt"
	"math"
	"net"
	"os/exec"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	iphlpapi = windows.NewLazySystemDLL("iphlpapi.dll")

	procGetSystemTimes       = kernel32.NewProc("GetSystemTimes")
	procGetSystemPowerStatus = kernel32.NewProc("GetSystemPowerStatus")
	procGetExtendedTcpTable  = iphlpapi.NewProc("GetExtendedTcpTable")
)

const (
	afInet                = 2
	tcpTableOwnerPIDList  = 3 // TCP_TABLE_OWNER_PID_LISTENER
	mibTcpStateListen     = 2
	errorInsufficientBuf  = 122
)

type systemPowerStatus struct {
	ACLineStatus        byte
	BatteryFlag         byte
	BatteryLifePercent  byte
	SystemStatusFlag    byte
	BatteryLifeTime     uint32
	BatteryFullLifeTime uint32
}

type mibTcpRowOwnerPID struct {
	State      uint32
	LocalAddr  uint32
	LocalPort  uint32
	RemoteAddr uint32
	RemotePort uint32
	OwningPID  uint32
}

// SystemMonitor collects live CPU utilization, memory usage, laptop battery status,
// active Wi-Fi SSID/signal, and listening TCP ports with owning process names.
func (b *windowsBackend) SystemMonitor(ctx context.Context, portFilter int, processFilter string) (*SystemMonitorReport, error) {
	cpuPct := sampleWindowsCPUPercent(ctx, 180*time.Millisecond)

	var memUsed, memTotal uint64
	var memPct float64
	var ms memoryStatusEx
	ms.Length = uint32(unsafe.Sizeof(ms))
	if r, _, _ := procGlobalMemoryStatusEx.Call(uintptr(unsafe.Pointer(&ms))); r != 0 {
		memTotal = ms.TotalPhys / (1024 * 1024)
		avail := ms.AvailPhys / (1024 * 1024)
		if memTotal >= avail {
			memUsed = memTotal - avail
		}
		if memTotal > 0 {
			memPct = math.Round(float64(memUsed)/float64(memTotal)*1000) / 10
		}
	}

	battery := readWindowsBattery()
	wifi := readWindowsWiFi(ctx)
	ports := readListeningTCPPorts(portFilter, processFilter)

	return &SystemMonitorReport{
		CPUPercent:     cpuPct,
		MemoryUsedMB:   memUsed,
		MemoryTotalMB:  memTotal,
		MemoryPercent:  memPct,
		Battery:        battery,
		WiFi:           wifi,
		ListeningPorts: ports,
		Timestamp:      time.Now().UTC(),
	}, nil
}

func fileTimeToUint64(ft windows.Filetime) uint64 {
	return (uint64(ft.HighDateTime) << 32) | uint64(ft.LowDateTime)
}

func sampleWindowsCPUPercent(ctx context.Context, window time.Duration) float64 {
	var idle1, kern1, user1 windows.Filetime
	if r, _, _ := procGetSystemTimes.Call(
		uintptr(unsafe.Pointer(&idle1)),
		uintptr(unsafe.Pointer(&kern1)),
		uintptr(unsafe.Pointer(&user1)),
	); r == 0 {
		return 0
	}
	if err := sleepCtx(ctx, window); err != nil {
		return 0
	}
	var idle2, kern2, user2 windows.Filetime
	if r, _, _ := procGetSystemTimes.Call(
		uintptr(unsafe.Pointer(&idle2)),
		uintptr(unsafe.Pointer(&kern2)),
		uintptr(unsafe.Pointer(&user2)),
	); r == 0 {
		return 0
	}
	dIdle := fileTimeToUint64(idle2) - fileTimeToUint64(idle1)
	dKern := fileTimeToUint64(kern2) - fileTimeToUint64(kern1)
	dUser := fileTimeToUint64(user2) - fileTimeToUint64(user1)
	total := dKern + dUser
	if total == 0 {
		return 0
	}
	busy := float64(total-dIdle) / float64(total) * 100.0
	if busy < 0 {
		busy = 0
	}
	if busy > 100 {
		busy = 100
	}
	return math.Round(busy*10) / 10
}

func readWindowsBattery() BatteryInfo {
	var sps systemPowerStatus
	if r, _, _ := procGetSystemPowerStatus.Call(uintptr(unsafe.Pointer(&sps))); r == 0 {
		return BatteryInfo{}
	}
	noBattery := (sps.BatteryFlag & 128) != 0 || sps.BatteryLifePercent == 255
	info := BatteryInfo{
		Present: !noBattery,
		OnAC:    sps.ACLineStatus == 1,
	}
	if !noBattery {
		info.Percent = int(sps.BatteryLifePercent)
		switch {
		case (sps.BatteryFlag & 8) != 0:
			info.Status = "charging"
		case info.OnAC && info.Percent >= 99:
			info.Status = "full"
		case info.OnAC:
			info.Status = "plugged_in"
		default:
			info.Status = "discharging"
		}
		if sps.BatteryLifeTime != 0xFFFFFFFF && sps.BatteryLifeTime > 0 {
			info.MinutesRem = int(sps.BatteryLifeTime / 60)
		}
	}
	return info
}

func readWindowsWiFi(ctx context.Context) WiFiInfo {
	cmdCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	cmd := exec.CommandContext(cmdCtx, "netsh", "wlan", "show", "interfaces")
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	out, err := cmd.Output()
	if err != nil {
		return WiFiInfo{}
	}
	var info WiFiInfo
	for _, rawLine := range strings.Split(string(out), "\n") {
		line := strings.TrimSpace(rawLine)
		k, v, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		k = strings.ToLower(strings.TrimSpace(k))
		v = strings.TrimSpace(v)
		switch k {
		case "name":
			if info.Interface == "" {
				info.Interface = v
			}
		case "state":
			if strings.EqualFold(v, "connected") {
				info.Connected = true
			}
		case "ssid":
			if info.SSID == "" {
				info.SSID = v
			}
		case "signal":
			clean := strings.TrimSuffix(v, "%")
			if n, err := strconv.Atoi(strings.TrimSpace(clean)); err == nil {
				info.SignalPercent = n
			}
		}
	}
	return info
}

func readListeningTCPPorts(portFilter int, processFilter string) []ListeningPort {
	if procGetExtendedTcpTable.Find() != nil {
		return []ListeningPort{}
	}
	var size uint32
	r, _, _ := procGetExtendedTcpTable.Call(0, uintptr(unsafe.Pointer(&size)), 1, afInet, tcpTableOwnerPIDList, 0)
	if r != errorInsufficientBuf && r != 0 {
		return []ListeningPort{}
	}
	if size < 4 {
		return []ListeningPort{}
	}
	buf := make([]byte, size+4096)
	size = uint32(len(buf))
	r, _, _ = procGetExtendedTcpTable.Call(
		uintptr(unsafe.Pointer(&buf[0])),
		uintptr(unsafe.Pointer(&size)),
		1,
		afInet,
		tcpTableOwnerPIDList,
		0,
	)
	if r != 0 {
		return []ListeningPort{}
	}

	numEntries := int(binary.LittleEndian.Uint32(buf[0:4]))
	rowSize := int(unsafe.Sizeof(mibTcpRowOwnerPID{}))
	if 4+numEntries*rowSize > len(buf) {
		numEntries = (len(buf) - 4) / rowSize
	}

	procFilterLow := strings.ToLower(strings.TrimSpace(processFilter))
	pidNames := make(map[uint32]string, 32)
	ports := make([]ListeningPort, 0, min(numEntries, 64))

	for i := 0; i < numEntries; i++ {
		off := 4 + i*rowSize
		row := (*mibTcpRowOwnerPID)(unsafe.Pointer(&buf[off]))
		if row.State != mibTcpStateListen {
			continue
		}
		// LocalPort is stored in network byte order in the low 16 bits.
		port := uint16((row.LocalPort&0xFF)<<8 | (row.LocalPort>>8)&0xFF)
		if portFilter > 0 && int(port) != portFilter {
			continue
		}
		procName, cached := pidNames[row.OwningPID]
		if !cached {
			procName = queryProcessName(row.OwningPID)
			if procName == "" && row.OwningPID == 4 {
				procName = "System"
			}
			pidNames[row.OwningPID] = procName
		}
		if procFilterLow != "" && !strings.Contains(strings.ToLower(procName), procFilterLow) {
			continue
		}
		var ipBytes [4]byte
		binary.LittleEndian.PutUint32(ipBytes[:], row.LocalAddr)
		ports = append(ports, ListeningPort{
			Protocol: "tcp",
			Address:  net.IPv4(ipBytes[0], ipBytes[1], ipBytes[2], ipBytes[3]).String(),
			Port:     port,
			PID:      row.OwningPID,
			Process:  procName,
		})
	}

	sort.Slice(ports, func(i, j int) bool {
		if ports[i].Port != ports[j].Port {
			return ports[i].Port < ports[j].Port
		}
		return ports[i].PID < ports[j].PID
	})
	if len(ports) > 120 {
		ports = ports[:120]
	}
	return ports
}

func formatGUID(g windows.GUID) string {
	return fmt.Sprintf("%08x-%04x-%04x-%02x%02x-%02x%02x%02x%02x%02x%02x",
		g.Data1, g.Data2, g.Data3,
		g.Data4[0], g.Data4[1],
		g.Data4[2], g.Data4[3], g.Data4[4], g.Data4[5], g.Data4[6], g.Data4[7],
	)
}
