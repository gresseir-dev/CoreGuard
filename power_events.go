// CoreGuard Enterprise - Windows Unexpected Shutdown & Kernel-Power Tracker (GPLv3)
package main

import (
    "fmt"
    "syscall"
    "time"
    "unsafe"

    "golang.org/x/sys/windows"
)

var (
    modWevtapi   = windows.NewLazySystemDLL("wevtapi.dll")
    procEvtQuery = modWevtapi.NewProc("EvtQuery")
    procEvtNext  = modWevtapi.NewProc("EvtNext")
    procEvtClose = modWevtapi.NewProc("EvtClose")
)

const (
    evtQueryChannelPath         = 0x1
    evtQueryReverseDirection    = 0x200
    errorNoMoreItems            = 259
)

type PowerStabilityStats struct {
    KernelPower41Count24h int `json:"kernel_power_41_24h"`
    Unexpected6008Count24h int `json:"unexpected_6008_24h"`
    SuddenReboots24h      int `json:"sudden_reboots_24h"`
    DiskUnsafeDelta24h    int `json:"disk_unsafe_delta_24h"`
}

func countSystemEvents24h(xpathQuery string) int {
    if err := modWevtapi.Load(); err != nil {
        return 0
    }
    channelPtr, _ := windows.UTF16PtrFromString("System")
    queryPtr, _ := windows.UTF16PtrFromString(xpathQuery)

    hResults, _, _ := procEvtQuery.Call(
        0,
        uintptr(unsafe.Pointer(channelPtr)),
        uintptr(unsafe.Pointer(queryPtr)),
        evtQueryChannelPath|evtQueryReverseDirection,
    )
    if hResults == 0 {
        return 0
    }
    defer procEvtClose.Call(hResults)

    count := 0
    var events [32]uintptr
    var returned uint32

    for {
        r1, _, err := procEvtNext.Call(
            hResults,
            uintptr(len(events)),
            uintptr(unsafe.Pointer(&events[0])),
            2000,
            0,
            uintptr(unsafe.Pointer(&returned)),
        )
        for i := uint32(0); i < returned; i++ {
            if events[i] != 0 {
                procEvtClose.Call(events[i])
            }
        }
        count += int(returned)
        if r1 == 0 {
            if errno, ok := err.(syscall.Errno); ok && errno == errorNoMoreItems {
                break
            }
            break
        }
        if count >= 200 {
            break
        }
    }
    return count
}

// QueryWindowsPowerStability24h возвращает число внезапных перезагрузок Windows за последние 24 часа
func QueryWindowsPowerStability24h() PowerStabilityStats {
    // 86400000 мс = 24 часа
    q41 := `*[System[Provider[@Name='Microsoft-Windows-Kernel-Power'] and (EventID=41) and TimeCreated[timediff(@SystemTime) <= 86400000]]]`
    q6008 := `*[System[Provider[@Name='EventLog'] and (EventID=6008) and TimeCreated[timediff(@SystemTime) <= 86400000]]]`

    c41 := countSystemEvents24h(q41)
    c6008 := countSystemEvents24h(q6008)

    // Kernel-Power 41 и EventLog 6008 часто пишутся парой при одном сбое, поэтому берём максимум из двух
    reboots := c41
    if c6008 > reboots {
        reboots = c6008
    }

    return PowerStabilityStats{
        KernelPower41Count24h:  c41,
        Unexpected6008Count24h: c6008,
        SuddenReboots24h:       reboots,
    }
}

// CalculateDiskUnsafeDelta24h вычисляет прирост счётчика UnsafeShutdowns по каждому диску за последние 24 часа
func CalculateDiskUnsafeDelta24h(currentDrives []DriveInfo, hist []HistorySnapshot, ignored map[int]bool) (int, map[int]int) {
    perDriveDelta := make(map[int]int)
    cutoff := time.Now().Unix() - 24*3600

    // Находим самый ранний снимок за последние 24 часа
    var baselineSnap *HistorySnapshot
    for i := range hist {
        if hist[i].Timestamp >= cutoff {
            baselineSnap = &hist[i]
            break
        }
    }
    if baselineSnap == nil {
        return 0, perDriveDelta
    }

    baselineMap := make(map[string]uint64)
    for _, hd := range baselineSnap.Drives {
        key := fmt.Sprintf("%d|%s", hd.Index, hd.Model)
        baselineMap[key] = hd.UnsafeShutdowns
    }

    maxDelta := 0
    for _, d := range currentDrives {
        if ignored != nil && ignored[d.Index] {
            continue
        }
        key := fmt.Sprintf("%d|%s", d.Index, d.Model)
        baseVal, exists := baselineMap[key]
        if !exists || (baseVal == 0 && d.UnsafeShutdowns > 0) {
            continue
        }
        if d.UnsafeShutdowns > baseVal {
            delta := int(d.UnsafeShutdowns - baseVal)
            perDriveDelta[d.Index] = delta
            if delta > maxDelta {
                maxDelta = delta
            }
        } else {
            perDriveDelta[d.Index] = 0
        }
    }
    return maxDelta, perDriveDelta
}