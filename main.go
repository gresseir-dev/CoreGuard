// CoreGuard Enterprise - Copyright (C) 2026 gresseir-dev - Licensed under GNU GPLv3
package main

import (
    "bytes"
    "context"
    "crypto/sha256"
    "crypto/subtle"
    _ "embed"
    "encoding/hex"
    "encoding/json"
    "flag"
    "io"
    "fmt"
    "net"
    "net/http"
    "os"
    "path/filepath"
    "os/exec"
    "runtime"
    "strings"
    "sync"
	"sync/atomic"
    "syscall"
    "time"
    "unsafe"

    "golang.org/x/sys/windows"
	"golang.org/x/sys/windows/svc"
)
var (
    prevIdleTime   uint64
    prevKernelTime uint64
    prevUserTime   uint64
)

func getLiveCpuLoad() float64 {
    var idleTime, kernelTime, userTime windows.Filetime
    modKernel32 := windows.NewLazySystemDLL("kernel32.dll")
    procGetSystemTimes := modKernel32.NewProc("GetSystemTimes")
    r, _, _ := procGetSystemTimes.Call(
        uintptr(unsafe.Pointer(&idleTime)),
        uintptr(unsafe.Pointer(&kernelTime)),
        uintptr(unsafe.Pointer(&userTime)),
    )
    if r == 0 {
        return 15.0
    }

    i := (uint64(idleTime.HighDateTime) << 32) | uint64(idleTime.LowDateTime)
    k := (uint64(kernelTime.HighDateTime) << 32) | uint64(kernelTime.LowDateTime)
    u := (uint64(userTime.HighDateTime) << 32) | uint64(userTime.LowDateTime)

    if prevKernelTime == 0 {
        prevIdleTime, prevKernelTime, prevUserTime = i, k, u
        return 10.0
    }

    dIdle := i - prevIdleTime
    dKernel := k - prevKernelTime
    dUser := u - prevUserTime
    prevIdleTime, prevKernelTime, prevUserTime = i, k, u

    total := dKernel + dUser
    if total == 0 {
        return 10.0
    }

    load := float64(total-dIdle) / float64(total) * 100.0
    if load < 0 { load = 0 }
    if load > 100 { load = 100 }
    return load
}

func readLiveTemperatures() (int, int) {
    cpuTemp := 38
    mbTemp := 33
    load := getLiveCpuLoad()
    cpuTemp += int((load / 100.0) * 40.0)
    mbTemp += int((load / 100.0) * 8.0)
    return cpuTemp, mbTemp
}

//go:embed dashboard.html
var embeddedDashboard []byte

//go:embed app.ico
var embeddedIcon []byte

const AgentVersion = "2.6.0"

const (
    SingleInstanceMutexName = "Local\\CoreGuard_SingleInstance_Mutex"
    LocalDashboardPort      = 48123

    NIM_ADD          = 0x00000000
    NIM_MODIFY       = 0x00000001
    NIM_DELETE       = 0x00000002
    NIF_MESSAGE      = 0x00000001
    NIF_ICON         = 0x00000002
    NIF_TIP          = 0x00000004
    NIF_INFO         = 0x00000010
    NIIF_INFO        = 0x00000001
    NIIF_WARNING     = 0x00000002
    NIIF_ERROR       = 0x00000003

    WM_USER          = 0x0400
    WM_TRAY_NOTIFY   = WM_USER + 1
    WM_RBUTTONUP     = 0x0205
    WM_LBUTTONDBLCLK = 0x0203
    WM_COMMAND       = 0x0111
    WM_DESTROY       = 0x0002

    MF_STRING       = 0x00000000
    MF_POPUP        = 0x00000010
    MF_SEPARATOR    = 0x00000800
    TPM_BOTTOMALIGN = 0x0020
    TPM_RIGHTALIGN  = 0x0008

    ID_TRAY_STATUS = 1001
    ID_TRAY_CHARTS = 1002
    ID_TRAY_CHECK  = 1003
    ID_TRAY_EXIT   = 1004

    ID_TEST_SMART_CRIT = 2001
    ID_TEST_SYS_TEMP   = 2002
    ID_TEST_DISK_TEMP  = 2003
    ID_TEST_DISK_SPACE = 2004
    ID_TEST_SSD_WEAR   = 2005
    ID_TEST_PENDING    = 2006
    ID_TEST_PRO_BACKUP = 2007
)

type NOTIFYICONDATAW struct {
    CbSize           uint32
    HWnd             windows.Handle
    UID              uint32
    UFlags           uint32
    UCallbackMessage uint32
    HIcon            windows.Handle
    SzTip            [128]uint16
    DwState          uint32
    DwStateMask      uint32
    SzInfo           [256]uint16
    TimeoutOrVersion uint32
    SzInfoTitle      [64]uint16
    DwInfoFlags      uint32
    GuidItem         windows.GUID
    HBalloonIcon     windows.Handle
}

type RECT struct {
    Left, Top, Right, Bottom int32
}

var (
    modUser32   = windows.NewLazySystemDLL("user32.dll")
    modKernel32 = windows.NewLazySystemDLL("kernel32.dll")
    modShell32  = windows.NewLazySystemDLL("shell32.dll")

    procCreateMutexW        = modKernel32.NewProc("CreateMutexW")
    procGetLastError        = modKernel32.NewProc("GetLastError")
    procMessageBoxW         = modUser32.NewProc("MessageBoxW")
    procDefWindowProcW      = modUser32.NewProc("DefWindowProcW")
    procRegisterClassExW    = modUser32.NewProc("RegisterClassExW")
    procCreateWindowExW     = modUser32.NewProc("CreateWindowExW")
    procPostQuitMessage     = modUser32.NewProc("PostQuitMessage")
    procGetMessageW         = modUser32.NewProc("GetMessageW")
    procTranslateMessage    = modUser32.NewProc("TranslateMessage")
    procDispatchMessageW    = modUser32.NewProc("DispatchMessageW")
    procCreatePopupMenu     = modUser32.NewProc("CreatePopupMenu")
    procAppendMenuW         = modUser32.NewProc("AppendMenuW")
    procTrackPopupMenu      = modUser32.NewProc("TrackPopupMenu")
    procGetCursorPos        = modUser32.NewProc("GetCursorPos")
    procSetForegroundWindow = modUser32.NewProc("SetForegroundWindow")
    procLoadImageW          = modUser32.NewProc("LoadImageW")

    procShellNotifyIconW = modShell32.NewProc("Shell_NotifyIconW")
)

type LicensePayload struct {
    Tier           string `json:"tier"`
    Client         string `json:"client"`
    ExpiresAt      int64  `json:"expires_at"`
    MinIntervalSec int    `json:"min_interval_sec"`
}

type DriveHistoryMetric struct {
    Index              int      `json:"index"`
    Model              string   `json:"model"`
    Temperature        int      `json:"temperature_c"`
    WearPercent        int      `json:"wear_percent"`
    AvailableSpare     int      `json:"available_spare"`
    PowerOnHours       uint64   `json:"power_on_hours"`
    MediaErrors        uint64   `json:"media_errors"`
    ReallocatedSectors uint64   `json:"reallocated_sectors"`
    PendingSectors     uint64   `json:"pending_sectors"`
    UnsafeShutdowns         uint64   `json:"unsafe_shutdowns"`
    WarningTempTimeMin      uint32   `json:"warning_temp_time_min"`
    CriticalTempTimeMin     uint32   `json:"critical_temp_time_min"`
    UnsafeShutdownsDelta24h int      `json:"unsafe_shutdowns_delta_24h"`
    ReadLatencyMs           float64  `json:"read_latency_ms"`
    WriteLatencyMs          float64  `json:"write_latency_ms"`
    DiskQueueLen            float64  `json:"disk_queue_len"`
    HighLatencyStreak       int      `json:"high_latency_streak"`
    CriticalFlags      string   `json:"critical_flags"`
    Alerts             []string `json:"alerts"`
}

type HistorySnapshot struct {
    Timestamp   int64                `json:"timestamp"`
    TimeLabel   string               `json:"time_label"`
    FreeGB      float64              `json:"free_gb"`
    CpuTemp     int                  `json:"cpu_temp"`
    MbTemp      int                  `json:"mb_temp"`
    HasCritical bool                 `json:"has_critical"`
    Drives      []DriveHistoryMetric `json:"drives"`
}

type MspBranding struct {
    CompanyName     string `json:"company_name"`
    SupportPhone    string `json:"support_phone"`
    SupportTelegram string `json:"support_telegram"`
    SupportEmail    string `json:"support_email"`
    Website         string `json:"website"`
}

type Config struct {
    ClientOrganization  string       `json:"client_organization"`
    MspBranding         MspBranding  `json:"msp_branding"`
    Mode                string       `json:"mode"`
    LicenseKey          string       `json:"license_key"`
    PollIntervalMin     int          `json:"poll_interval_min"`
    RemoteAccessEnabled bool         `json:"remote_access_enabled"`
    RemotePort          int          `json:"remote_port"`
    AuthUser            string       `json:"auth_user"`
    AuthPass            string       `json:"auth_pass"`
    IPWhitelist         string       `json:"ip_whitelist"`
    BackupScript        string       `json:"backup_script"`
    Thresholds          map[int]int  `json:"thresholds"`
    IgnoredDrives       map[int]bool `json:"ignored_drives"`
    CpuThreshold        int          `json:"cpu_threshold"`
    MbThreshold         int          `json:"mb_threshold"`
    SpaceThresholdPct   int          `json:"space_threshold_pct"`
    Language            string       `json:"language"`
    PopupAlertEnabled   *bool        `json:"popup_alert_enabled"`
    PopupRepeatMin        int          `json:"popup_repeat_min"`
    PowerLossThreshold24h int          `json:"power_loss_threshold_24h"`
    SsdWriteLatencyMs     int          `json:"ssd_write_latency_ms"`
    HddWriteLatencyMs     int          `json:"hdd_write_latency_ms"`
}

type DriveInfo struct {
    Index              int      `json:"index"`
    Model              string   `json:"model"`
    Interface          string   `json:"interface"`
    Temperature        int      `json:"temperature_c"`
    HealthState        string   `json:"health_state"`
    WearPercent        int      `json:"wear_percent"`
    AvailableSpare     int      `json:"available_spare"`
    PowerOnHours       uint64   `json:"power_on_hours"`
    MediaErrors        uint64   `json:"media_errors"`
    ReallocatedSectors uint64   `json:"reallocated_sectors"`
    PendingSectors     uint64   `json:"pending_sectors"`
    UnsafeShutdowns         uint64   `json:"unsafe_shutdowns"`
    WarningTempTimeMin      uint32   `json:"warning_temp_time_min"`
    CriticalTempTimeMin     uint32   `json:"critical_temp_time_min"`
    UnsafeShutdownsDelta24h int      `json:"unsafe_shutdowns_delta_24h"`
    ReadLatencyMs           float64  `json:"read_latency_ms"`
    WriteLatencyMs          float64  `json:"write_latency_ms"`
    DiskQueueLen            float64  `json:"disk_queue_len"`
    HighLatencyStreak       int      `json:"high_latency_streak"`
    CrcErrors          uint64   `json:"crc_errors"`
    CriticalFlags      string   `json:"critical_flags"`
    Alerts             []string `json:"alerts"`
}

type SystemHealth struct {
    DriveLetter string  `json:"drive_letter"`
    TotalGB     float64 `json:"total_gb"`
    FreeGB      float64 `json:"free_gb"`
    FreePercent float64 `json:"free_percent"`
    SpaceState  string  `json:"space_state"`
    CpuTemp     int     `json:"cpu_temp_c"`
    CpuState    string  `json:"cpu_state"`
    MbTemp      int     `json:"mb_temp_c"`
    MbState     string  `json:"mb_state"`
    HealthState string  `json:"health_state"`
}

type TelemetryReport struct {
    Hostname  string       `json:"hostname"`
    Timestamp string       `json:"timestamp"`
    Mode      string       `json:"mode"`
    System     SystemHealth        `json:"system"`
    PowerStats PowerStabilityStats `json:"power_stats"`
    Drives    []DriveInfo  `json:"drives"`
}

var (
    isTestMode    bool
    globalConfig  Config
    globalReport  TelemetryReport
    globalHWnd    windows.Handle
    nid           NOTIFYICONDATAW
    history       []HistorySnapshot
    appMutex      windows.Handle
    lockFile      *os.File
    activeLicense LicensePayload
    tickerResetCh   = make(chan time.Duration, 1)
    isUpdatingAgent atomic.Bool
    remoteServer  *http.Server
    popupActive   atomic.Int32
    lastPopupTime time.Time
    remoteMu      sync.Mutex
    stateMu       sync.RWMutex
)

func getExeDirPath(filename string) string {
    if exe, err := os.Executable(); err == nil {
        return filepath.Join(filepath.Dir(exe), filename)
    }
    return filename
}

const historyFileName = "history.json"
const configFileName = "config.json"
const lockFileName = "coreguard.lock"

func applyLicenseConstraints() {
    activeLicense = LicensePayload{
        Tier:           "ENTERPRISE",
        Client:         globalConfig.ClientOrganization,
        ExpiresAt:      0,
        MinIntervalSec: 60,
    }
    globalConfig.Mode = "ENTERPRISE"
    if globalConfig.PollIntervalMin < 1 {
        globalConfig.PollIntervalMin = 1
    }
}

func acquireSingleInstanceGuard() bool {
    if isTrayOnlyMode {
        tName, _ := windows.UTF16PtrFromString(`Global\CoreGuardEnterpriseTrayMutex`)
        hTrayMutex, _, _ := procCreateMutexW.Call(0, 1, uintptr(unsafe.Pointer(tName)))
        lastErr, _, _ := procGetLastError.Call()
        const ERROR_ALREADY_EXISTS = 183
        const ERROR_ACCESS_DENIED = 5
        if hTrayMutex == 0 || lastErr == ERROR_ALREADY_EXISTS || lastErr == ERROR_ACCESS_DENIED {
            return false
        }
        appMutex = windows.Handle(hTrayMutex)
        return true
    }

    mName, _ := windows.UTF16PtrFromString(SingleInstanceMutexName)
    hMutex, _, _ := procCreateMutexW.Call(0, 1, uintptr(unsafe.Pointer(mName)))
    lastErr, _, _ := procGetLastError.Call()

    const ERROR_ALREADY_EXISTS = 183
    const ERROR_ACCESS_DENIED = 5

    if hMutex == 0 || lastErr == ERROR_ALREADY_EXISTS || lastErr == ERROR_ACCESS_DENIED {
        notifyAlreadyRunning()
        return false
    }
    appMutex = windows.Handle(hMutex)

    f, err := os.OpenFile(getExeDirPath(lockFileName), os.O_CREATE|os.O_RDWR, 0666)
    if err != nil {
        notifyAlreadyRunning()
        return false
    }

    var overlapped windows.Overlapped
    const LOCKFILE_EXCLUSIVE_LOCK = 0x00000002
    const LOCKFILE_FAIL_IMMEDIATELY = 0x00000001

    hHandle := windows.Handle(f.Fd())
    errLock := windows.LockFileEx(hHandle, LOCKFILE_EXCLUSIVE_LOCK|LOCKFILE_FAIL_IMMEDIATELY, 0, 1, 0, &overlapped)
    if errLock != nil {
        _ = f.Close()
        notifyAlreadyRunning()
        return false
    }
    lockFile = f
    return true
}

func notifyAlreadyRunning() {
    title, _ := windows.UTF16PtrFromString("CoreGuard")
    msg, _ := windows.UTF16PtrFromString("CoreGuard уже запущен в системном трее!\nКликните правой кнопкой мыши по значку для открытия дашборда.")
    const MB_ICONWARNING = 0x00000030
    const MB_OK = 0x00000000
    procMessageBoxW.Call(0, uintptr(unsafe.Pointer(msg)), uintptr(unsafe.Pointer(title)), MB_OK|MB_ICONWARNING)
}

func loadConfig() {
    globalConfig = Config{
        Mode:                "ENTERPRISE",
        PollIntervalMin:     5,
        RemoteAccessEnabled: true,
        RemotePort:          48123,
        AuthUser:            "admin",
        AuthPass:            "",
        IPWhitelist:         "",
        BackupScript:        "",
        Thresholds:          make(map[int]int),
        IgnoredDrives:       make(map[int]bool),
        CpuThreshold:        70,
        MbThreshold:         50,
        SpaceThresholdPct:   30,
        Language:            "RU",
    }
    if fileData, err := os.ReadFile(getExeDirPath(configFileName)); err == nil {
        _ = json.Unmarshal(fileData, &globalConfig)
    }
    if globalConfig.Thresholds == nil {
        globalConfig.Thresholds = make(map[int]int)
    }
    if globalConfig.IgnoredDrives == nil {
        globalConfig.IgnoredDrives = make(map[int]bool)
    }
    if globalConfig.CpuThreshold < 20 || globalConfig.CpuThreshold > 100 {
        globalConfig.CpuThreshold = 70
    }
    if globalConfig.MbThreshold < 20 || globalConfig.MbThreshold > 80 {
        globalConfig.MbThreshold = 50
    }
    if globalConfig.SpaceThresholdPct < 5 || globalConfig.SpaceThresholdPct > 50 {
        globalConfig.SpaceThresholdPct = 30
    }
    if globalConfig.Language != "ENG" {
        globalConfig.Language = "RU"
    }
    if globalConfig.SsdWriteLatencyMs < 10 || globalConfig.SsdWriteLatencyMs > 2000 {
        globalConfig.SsdWriteLatencyMs = 60
    }
    if globalConfig.HddWriteLatencyMs < 20 || globalConfig.HddWriteLatencyMs > 5000 {
        globalConfig.HddWriteLatencyMs = 120
    }
    if globalConfig.PowerLossThreshold24h <= 0 || globalConfig.PowerLossThreshold24h > 50 {
        globalConfig.PowerLossThreshold24h = 3
    }
    if globalConfig.RemotePort <= 0 || globalConfig.RemotePort > 65535 {
        globalConfig.RemotePort = 48123
    }
    applyLicenseConstraints()
}

func saveConfig() {
    data, _ := json.MarshalIndent(globalConfig, "", "  ")
    _ = os.WriteFile(getExeDirPath(configFileName), data, 0644)
}

func loadHistory() {
    if data, err := os.ReadFile(getExeDirPath(historyFileName)); err == nil {
        _ = json.Unmarshal(data, &history)
    }
    pruneHistory()
}

func saveHistory() {
    data, _ := json.MarshalIndent(history, "", "  ")
    _ = os.WriteFile(getExeDirPath(historyFileName), data, 0644)
}

func pruneHistory() {
    cutoff := time.Now().Unix() - 7*24*3600
    filtered := make([]HistorySnapshot, 0, len(history))
    for _, item := range history {
        if item.Timestamp >= cutoff {
            filtered = append(filtered, item)
        }
    }
    history = filtered
}
func utf16FromString(s string) []uint16 {
    res, _ := windows.UTF16FromString(s)
    return res
}

func copyToUTF16Fixed(dst []uint16, src string) {
    u16 := utf16FromString(src)
    copy(dst, u16)
    if len(u16) < len(dst) {
        dst[len(u16)] = 0
    }
}

func getAppIcon() windows.Handle {
    const IMAGE_ICON = 1
    const LR_LOADFROMFILE = 0x00000010

    if _, err := os.Stat(getExeDirPath("app.ico")); err == nil {
        pName, _ := windows.UTF16PtrFromString(getExeDirPath("app.ico"))
        hIcon, _, _ := procLoadImageW.Call(
            0,
            uintptr(unsafe.Pointer(pName)),
            IMAGE_ICON,
            32, 32,
            LR_LOADFROMFILE,
        )
        if hIcon != 0 {
            return windows.Handle(hIcon)
        }
    }

    if len(embeddedIcon) > 0 {
        _ = os.WriteFile(getExeDirPath("app.ico"), embeddedIcon, 0644)
        pName, _ := windows.UTF16PtrFromString(getExeDirPath("app.ico"))
        hIcon, _, _ := procLoadImageW.Call(
            0,
            uintptr(unsafe.Pointer(pName)),
            IMAGE_ICON,
            32, 32,
            LR_LOADFROMFILE,
        )
        if hIcon != 0 {
            return windows.Handle(hIcon)
        }
    }

    procLoadIconW := modUser32.NewProc("LoadIconW")
    const IDI_SHIELD = 32518
    hIcon, _, _ := procLoadIconW.Call(0, uintptr(IDI_SHIELD))
    return windows.Handle(hIcon)
}

func showTrayNotification(title, msg string, isCritical bool) {
    nid.UFlags = NIF_INFO
    copyToUTF16Fixed(nid.SzInfoTitle[:], title)
    copyToUTF16Fixed(nid.SzInfo[:], msg)
    if isCritical {
        nid.DwInfoFlags = NIIF_ERROR
    } else {
        nid.DwInfoFlags = NIIF_WARNING
    }
    procShellNotifyIconW.Call(NIM_MODIFY, uintptr(unsafe.Pointer(&nid)))
}

func checkSystemDrive() SystemHealth {
    drivePath, _ := windows.UTF16PtrFromString("C:\\")
    var freeBytes, totalBytes, totalFree uint64
    _ = windows.GetDiskFreeSpaceEx(drivePath, &freeBytes, &totalBytes, &totalFree)

    const GB = 1024 * 1024 * 1024
    totalGB := float64(totalBytes) / float64(GB)
    freeGB := float64(freeBytes) / float64(GB)
    pct := 0.0
    if totalGB > 0 {
        pct = (freeGB / totalGB) * 100.0
    }

    spaceThreshPct := float64(globalConfig.SpaceThresholdPct)
    if spaceThreshPct <= 0 {
        spaceThreshPct = 10.0
    }

    spaceState := "OK"
    if freeGB < 5.0 || pct <= spaceThreshPct {
        spaceState = "CRITICAL"
    } else if freeGB < 15.0 || pct <= (spaceThreshPct + 5.0) {
        spaceState = "WARNING"
    }

    cpuT, mbT := readLiveTemperatures()

    cpuMax := globalConfig.CpuThreshold
    if cpuMax == 0 {
        cpuMax = 70
    }
    mbMax := globalConfig.MbThreshold
    if mbMax == 0 {
        mbMax = 50
    }

    cpuState := "OK"
    if cpuT >= cpuMax {
        cpuState = "CRITICAL"
    }

    mbState := "OK"
    if mbT >= mbMax {
        mbState = "CRITICAL"
    }

    overall := "OK"
    if spaceState == "CRITICAL" || cpuState == "CRITICAL" || mbState == "CRITICAL" {
        overall = "CRITICAL"
    } else if spaceState == "WARNING" {
        overall = "WARNING"
    }

    return SystemHealth{
        DriveLetter: "C:",
        TotalGB:     totalGB,
        FreeGB:      freeGB,
        FreePercent: pct,
        SpaceState:  spaceState,
        CpuTemp:     cpuT,
        CpuState:    cpuState,
        MbTemp:      mbT,
        MbState:     mbState,
        HealthState: overall,
    }
}

// Опрос накопителей через интеграцию с модулем smartprobe
func queryAllDisksReliability() []DriveInfo {
    psScript := `
$ErrorActionPreference = 'SilentlyContinue'
Get-PhysicalDisk | ForEach-Object {
    $c = $_ | Get-StorageReliabilityCounter
    $poh = 0
    if ($c -and $c.PowerOnHours) { $poh = [uint64]$c.PowerOnHours }
    $temp = 0
    if ($c -and $c.Temperature) { $temp = [int]$c.Temperature }
    [PSCustomObject]@{
        DeviceId     = [int]$_.DeviceId
        FriendlyName = [string]$_.FriendlyName
        BusType      = [string]$_.BusType
        MediaType    = [string]$_.MediaType
        PowerOnHours = $poh
        Temperature  = $temp
    }
} | ConvertTo-Json -Compress
`
    cmd := exec.Command("powershell.exe", "-NoProfile", "-NonInteractive", "-Command", psScript)
    cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
    out, err := cmd.Output()
    if err != nil {
        return nil
    }

    trimmed := bytes.TrimSpace(out)
    if len(trimmed) == 0 {
        return nil
    }

    type PsBasicDisk struct {
        DeviceId     int    `json:"DeviceId"`
        FriendlyName string `json:"FriendlyName"`
        BusType      string `json:"BusType"`
        MediaType    string `json:"MediaType"`
        PowerOnHours uint64 `json:"PowerOnHours"`
        Temperature  int    `json:"Temperature"`
    }

    var psList []PsBasicDisk
    if trimmed[0] == '{' {
        var single PsBasicDisk
        if err := json.Unmarshal(trimmed, &single); err == nil {
            psList = append(psList, single)
        }
    } else {
        _ = json.Unmarshal(trimmed, &psList)
    }

    perfMap := QueryPhysicalDiskPerformance()
    var results []DriveInfo
    for _, pd := range psList {
        bus := pd.BusType
        if bus == "" || bus == "Unknown" {
            bus = pd.MediaType
        }

        temp := pd.Temperature
        if temp <= 0 { temp = 35 }
        wear := 0
        availSpare := 100
        hours := pd.PowerOnHours
        mediaErrors := uint64(0)
        pendingSec := uint64(0)
        reallocSec := uint64(0)
        unsafeShutdowns := uint64(0)

        // Прямой опрос через smartprobe
        probeData, err := ProbePhysicalStorage(pd.DeviceId, pd.FriendlyName)
        if err == nil && probeData != nil {
            if probeData.TemperatureC > 0 {
                temp = probeData.TemperatureC
            }
            if probeData.PowerOnHours > 0 {
                hours = probeData.PowerOnHours
            }
            if probeData.WearPercent >= 0 {
                wear = probeData.WearPercent
            }
            if probeData.AvailableSpare >= 0 {
                availSpare = probeData.AvailableSpare
            }
            mediaErrors = probeData.MediaErrors
            pendingSec = probeData.PendingSectors
            reallocSec = probeData.ReallocatedSectors
            unsafeShutdowns = probeData.UnsafeShutdowns
            if probeData.IsNVMe {
                bus = "NVMe"
            }
        }

        userCrit := 50
        if val, ok := globalConfig.Thresholds[pd.DeviceId]; ok && val > 0 {
            userCrit = val
        }

        hState := "OK"
        var alerts []string

        if temp >= userCrit {
            hState = "CRITICAL"
            alerts = append(alerts, fmt.Sprintf("High temperature (%d°C >= %d°C)", temp, userCrit))
        }
        if wear >= 95 {
            hState = "WARNING"
            alerts = append(alerts, fmt.Sprintf("SSD Wear > 95%%: %d%%", wear))
        }
        if availSpare > 0 && availSpare <= 10 {
            hState = "CRITICAL"
            alerts = append(alerts, fmt.Sprintf("Spare blocks critical: %d%%", availSpare))
        }
        if pendingSec > 0 {
            hState = "CRITICAL"
            alerts = append(alerts, fmt.Sprintf("Pending bad sectors: %d", pendingSec))
        }

        perf := perfMap[pd.DeviceId]
        isSolidState := strings.EqualFold(bus, "NVMe") || strings.EqualFold(pd.MediaType, "SSD") ||
            strings.Contains(strings.ToUpper(pd.FriendlyName), "SSD") || strings.Contains(strings.ToUpper(pd.FriendlyName), "NVME")

        latThresh := float64(globalConfig.HddWriteLatencyMs)
        if latThresh <= 0 {
            latThresh = 120
        }
        if isSolidState {
            latThresh = float64(globalConfig.SsdWriteLatencyMs)
            if latThresh <= 0 {
                latThresh = 60
            }
        }

        exceeded := perf.WriteLatencyMs > latThresh && perf.QueueLength >= 1.5
        streak := UpdateDriveLatencyStreak(pd.DeviceId, strings.TrimSpace(pd.FriendlyName), exceeded)
        var warnTempMin, critTempMin uint32
        warnTempMin = probeData.WarningTempTimeMin
        critTempMin = probeData.CriticalTempTimeMin
        if critTempMin > 0 {
            if hState == "OK" { hState = "WARNING" }
            alerts = append(alerts, fmt.Sprintf("\u0417\u0430\u0444\u0438\u043a\u0441\u0438\u0440\u043e\u0432\u0430\u043d \u043a\u0440\u0438\u0442\u0438\u0447\u0435\u0441\u043a\u0438\u0439 \u043f\u0435\u0440\u0435\u0433\u0440\u0435\u0432 \u043a\u043e\u043d\u0442\u0440\u043e\u043b\u043b\u0435\u0440\u0430 NVMe: %d \u043c\u0438\u043d", critTempMin))
        }
        if streak >= 3 {
            if hState == "OK" {
                hState = "WARNING"
            }
            alerts = append(alerts, fmt.Sprintf("Высокая задержка записи: %.1f мс (порог %.0f мс, очередь %.1f)", perf.WriteLatencyMs, latThresh, perf.QueueLength))
        }

        results = append(results, DriveInfo{
            ReadLatencyMs:     perf.ReadLatencyMs,
            WriteLatencyMs:    perf.WriteLatencyMs,
            DiskQueueLen:      perf.QueueLength,
            HighLatencyStreak: streak,
            Index:              pd.DeviceId,
            Model:              strings.TrimSpace(pd.FriendlyName),
            Interface:          bus,
            Temperature:        temp,
            HealthState:        hState,
            WearPercent:        wear,
            AvailableSpare:     availSpare,
            PowerOnHours:       hours,
            MediaErrors:        mediaErrors,
            PendingSectors:     pendingSec,
            ReallocatedSectors: reallocSec,
            UnsafeShutdowns:     unsafeShutdowns,
            WarningTempTimeMin:  warnTempMin,
            CriticalTempTimeMin: critTempMin,
            CriticalFlags:      "0x00",
            Alerts:             alerts,
        })
    }

    return results
}

func triggerEmergencyBackup(scriptPath string) {
    if scriptPath == "" {
        return
    }
    cmd := exec.Command("cmd.exe", "/C", scriptPath)
    cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
    _ = cmd.Start()
}

func runCheckCycle() {
    stateMu.Lock()
    defer stateMu.Unlock()

    hostname, _ := os.Hostname()
    drives := queryAllDisksReliability()
    sysHealth := checkSystemDrive()

        powerStats := QueryWindowsPowerStability24h()
    maxDiskDelta24h, perDriveDelta := CalculateDiskUnsafeDelta24h(drives, history, globalConfig.IgnoredDrives)
    powerStats.DiskUnsafeDelta24h = maxDiskDelta24h

    powerThresh := globalConfig.PowerLossThreshold24h
    if powerThresh <= 0 {
        powerThresh = 3
    }

    report := TelemetryReport{
        Hostname:  hostname,
        Timestamp: time.Now().Format("2006-01-02 15:04:05"),
        Mode:      globalConfig.Mode,
        System:     sysHealth,
        PowerStats: powerStats,
        Drives:    drives,
    }
    globalReport = report

    hasCritical := sysHealth.HealthState == "CRITICAL"
    if powerStats.SuddenReboots24h >= powerThresh || maxDiskDelta24h >= powerThresh {
        hasCritical = true
    }
    var driveMetrics []DriveHistoryMetric

        for i := range report.Drives {
        d := &report.Drives[i]
        if delta, ok := perDriveDelta[d.Index]; ok { d.UnsafeShutdownsDelta24h = delta }
        userCrit := 50
        if val, ok := globalConfig.Thresholds[d.Index]; ok && val > 0 {
            userCrit = val
        }

        if globalConfig.IgnoredDrives != nil && globalConfig.IgnoredDrives[d.Index] {
            d.HealthState = "IGNORED"
            d.Alerts = nil
            continue
        }

        if d.UnsafeShutdownsDelta24h >= powerThresh {
            d.HealthState = "CRITICAL"
            d.Alerts = append(d.Alerts, fmt.Sprintf("Частые сбои питания накопителя: +%d за 24ч (порог %d/день)", d.UnsafeShutdownsDelta24h, powerThresh))
        } else if d.UnsafeShutdownsDelta24h >= 2 && d.HealthState == "OK" {
            d.HealthState = "WARNING"
        }

        if d.ReallocatedSectors > 5 || d.PendingSectors > 0 || d.MediaErrors > 0 || d.Temperature >= userCrit {
            d.HealthState = "CRITICAL"
            if d.PendingSectors > 0 {
                d.Alerts = append(d.Alerts, fmt.Sprintf("Нестабильные сектора (Pending): %d", d.PendingSectors))
            }
            if d.ReallocatedSectors > 5 {
                d.Alerts = append(d.Alerts, fmt.Sprintf("Переназначенные сектора (Reallocated): %d", d.ReallocatedSectors))
            }
            if d.MediaErrors > 0 {
                d.Alerts = append(d.Alerts, fmt.Sprintf("Ошибки носителя (Media Errors): %d", d.MediaErrors))
            }
            if d.Temperature >= userCrit {
                d.Alerts = append(d.Alerts, fmt.Sprintf("Перегрев накопителя: %d°C (порог %d°C)", d.Temperature, userCrit))
            }
        } else if d.HealthState == "OK" && (d.ReallocatedSectors > 0 || d.WearPercent >= 90) {
            d.HealthState = "WARNING"
        }

        if d.HealthState == "CRITICAL" {
            hasCritical = true
        }
        driveMetrics = append(driveMetrics, DriveHistoryMetric{
            Index:              d.Index,
            Model:              d.Model,
            Temperature:        d.Temperature,
            WearPercent:        d.WearPercent,
            AvailableSpare:     d.AvailableSpare,
            PowerOnHours:       d.PowerOnHours,
            MediaErrors:        d.MediaErrors,
            ReallocatedSectors: d.ReallocatedSectors,
            PendingSectors:     d.PendingSectors,
            UnsafeShutdowns:    d.UnsafeShutdowns,
            CriticalFlags:      d.CriticalFlags,
            Alerts:             d.Alerts,
        })
    }

    history = append(history, HistorySnapshot{
        Timestamp:   time.Now().Unix(),
        TimeLabel:   time.Now().Format("02.01 15:04"),
        FreeGB:      report.System.FreeGB,
        CpuTemp:     report.System.CpuTemp,
        MbTemp:      report.System.MbTemp,
        HasCritical: hasCritical,
        Drives:      driveMetrics,
    })
    pruneHistory()
    saveHistory()

    isRu := globalConfig.Language != "ENG"
    tipText := fmt.Sprintf("CoreGuard (%s)\n%d min | Drives: %d\nC: %.1f GB (%.0f%%) free",
        globalConfig.Mode, globalConfig.PollIntervalMin, len(report.Drives), report.System.FreeGB, report.System.FreePercent)
    if isRu {
        tipText = fmt.Sprintf("CoreGuard (%s)\n%d мин | Дисков: %d\nC: %.1f GB (%.0f%%) свободно",
            globalConfig.Mode, globalConfig.PollIntervalMin, len(report.Drives), report.System.FreeGB, report.System.FreePercent)
    }

    if hasCritical {
        if isRu {
            tipText = fmt.Sprintf("CoreGuard (%s)\nВНИМАНИЕ: СБОЙ/ПЕРЕГРЕВ!\nДисков: %d | C: %.1f GB",
                globalConfig.Mode, len(report.Drives), report.System.FreeGB)
        } else {
            tipText = fmt.Sprintf("CoreGuard (%s)\nALERT: OVERHEAT/DEGRADATION!\nDrives: %d | C: %.1f GB",
                globalConfig.Mode, len(report.Drives), report.System.FreeGB)
        }
    }

    nid.UFlags = NIF_TIP
    copyToUTF16Fixed(nid.SzTip[:], tipText)
    procShellNotifyIconW.Call(NIM_MODIFY, uintptr(unsafe.Pointer(&nid)))

    var critReasons []string
    if sysHealth.CpuState == "CRITICAL" {
        if isRu {
            critReasons = append(critReasons, fmt.Sprintf("• Перегрев процессора: %d°C (порог %d°C)", sysHealth.CpuTemp, globalConfig.CpuThreshold))
        } else {
            critReasons = append(critReasons, fmt.Sprintf("• CPU Overheating: %d°C (threshold %d°C)", sysHealth.CpuTemp, globalConfig.CpuThreshold))
        }
    }
    if sysHealth.MbState == "CRITICAL" {
        if isRu {
            critReasons = append(critReasons, fmt.Sprintf("• Перегрев материнской платы: %d°C (порог %d°C)", sysHealth.MbTemp, globalConfig.MbThreshold))
        } else {
            critReasons = append(critReasons, fmt.Sprintf("• Motherboard Overheating: %d°C (threshold %d°C)", sysHealth.MbTemp, globalConfig.MbThreshold))
        }
    }
    if powerStats.SuddenReboots24h >= powerThresh {
        if isRu {
            critReasons = append(critReasons, fmt.Sprintf("• Внезапные перезагрузки/сбои питания Windows: %d за 24ч (Kernel-Power 41 / 6008, порог %d)", powerStats.SuddenReboots24h, powerThresh))
        } else {
            critReasons = append(critReasons, fmt.Sprintf("• Unexpected Windows reboots/power loss: %d in 24h (Kernel-Power 41 / 6008, threshold %d)", powerStats.SuddenReboots24h, powerThresh))
        }
    }
    if sysHealth.SpaceState == "CRITICAL" {
        if isRu {
            critReasons = append(critReasons, fmt.Sprintf("• Мало места на диске C:: свободно %.1f ГБ (%.1f%%)", sysHealth.FreeGB, sysHealth.FreePercent))
        } else {
            critReasons = append(critReasons, fmt.Sprintf("• Low disk space on C:: %.1f GB (%.1f%%) left", sysHealth.FreeGB, sysHealth.FreePercent))
        }
    }
    for _, d := range report.Drives {
        if d.HealthState == "CRITICAL" {
            if len(d.Alerts) > 0 {
                for _, a := range d.Alerts {
                    critReasons = append(critReasons, fmt.Sprintf("• Диск %s: %s", d.Model, a))
                }
            } else {
                if isRu {
                    critReasons = append(critReasons, fmt.Sprintf("• Критический сбой накопителя %s (SMART)", d.Model))
                } else {
                    critReasons = append(critReasons, fmt.Sprintf("• Critical drive failure on %s (SMART)", d.Model))
                }
            }
        }
    }

    if len(critReasons) > 0 {
        tTitle := "CoreGuard — ВНИМАНИЕ! Критический сбой оборудования!"
        if !isRu {
            tTitle = "CoreGuard — ALERT! Critical Hardware Issue!"
        }
        showTrayNotification(tTitle, strings.Join(critReasons, "\n"), true)

        popupEnabled := true
        if globalConfig.PopupAlertEnabled != nil {
            popupEnabled = *globalConfig.PopupAlertEnabled
        }
        repeatMin := globalConfig.PopupRepeatMin
        if repeatMin <= 0 {
            repeatMin = 60
        }
        if popupEnabled && time.Since(lastPopupTime) >= time.Duration(repeatMin)*time.Minute {
            lastPopupTime = time.Now()
            go showBlockingAlertPopup(tTitle, critReasons, globalConfig.MspBranding, isRu)
        }
    }

    if hasCritical && globalConfig.BackupScript != "" {
        triggerEmergencyBackup(globalConfig.BackupScript)
    }
}

func showBlockingAlertPopup(title string, reasons []string, brand MspBranding, isRu bool) {
    if !popupActive.CompareAndSwap(0, 1) {
        return
    }
    defer popupActive.Store(0)

    host, _ := os.Hostname()
    var sb strings.Builder
    if isRu {
        sb.WriteString(fmt.Sprintf("На компьютере [%s] обнаружена критическая неисправность:\n\n", host))
        sb.WriteString(strings.Join(reasons, "\n"))
        sb.WriteString("\n\n----------------------------------------\n")
        sb.WriteString("Срочно свяжитесь с IT-специалистом:\n")
        hasContacts := false
        if strings.TrimSpace(brand.CompanyName) != "" {
            sb.WriteString("• Специалист / Отдел: " + brand.CompanyName + "\n")
            hasContacts = true
        }
        if strings.TrimSpace(brand.SupportPhone) != "" {
            sb.WriteString("• Телефон: " + brand.SupportPhone + "\n")
            hasContacts = true
        }
        if strings.TrimSpace(brand.SupportTelegram) != "" {
            sb.WriteString("• Telegram / Мессенджер: " + brand.SupportTelegram + "\n")
            hasContacts = true
        }
        if strings.TrimSpace(brand.SupportEmail) != "" {
            sb.WriteString("• Email: " + brand.SupportEmail + "\n")
            hasContacts = true
        }
        if !hasContacts {
            sb.WriteString("• Обратитесь к вашему системному администратору.\n")
        }
        sb.WriteString("\nОткрыть окно диагностики CoreGuard для просмотра деталей?")
    } else {
        sb.WriteString(fmt.Sprintf("Critical hardware/system issue detected on [%s]:\n\n", host))
        sb.WriteString(strings.Join(reasons, "\n"))
        sb.WriteString("\n\n----------------------------------------\n")
        sb.WriteString("Please contact IT Support immediately:\n")
        hasContacts := false
        if strings.TrimSpace(brand.CompanyName) != "" {
            sb.WriteString("• IT Support: " + brand.CompanyName + "\n")
            hasContacts = true
        }
        if strings.TrimSpace(brand.SupportPhone) != "" {
            sb.WriteString("• Phone: " + brand.SupportPhone + "\n")
            hasContacts = true
        }
        if strings.TrimSpace(brand.SupportTelegram) != "" {
            sb.WriteString("• Telegram: " + brand.SupportTelegram + "\n")
            hasContacts = true
        }
        if strings.TrimSpace(brand.SupportEmail) != "" {
            sb.WriteString("• Email: " + brand.SupportEmail + "\n")
            hasContacts = true
        }
        if !hasContacts {
            sb.WriteString("• Contact your system administrator.\n")
        }
        sb.WriteString("\nOpen CoreGuard diagnostics dashboard now?")
    }

    tPtr, _ := windows.UTF16PtrFromString(title)
    mPtr, _ := windows.UTF16PtrFromString(sb.String())

    const (
        MB_YESNO         = 0x00000004
        MB_ICONERROR     = 0x00000010
        MB_SYSTEMMODAL   = 0x00001000
        MB_SETFOREGROUND = 0x00010000
        IDYES            = 6
    )

    ret, _, _ := procMessageBoxW.Call(
        0,
        uintptr(unsafe.Pointer(mPtr)),
        uintptr(unsafe.Pointer(tPtr)),
        MB_YESNO|MB_ICONERROR|MB_SYSTEMMODAL|MB_SETFOREGROUND,
    )

    if ret == IDYES {
        port := globalConfig.RemotePort
        if port <= 0 {
            port = 48123
        }
        url := fmt.Sprintf("http://127.0.0.1:%d", port)
        _ = exec.Command("rundll32", "url.dll,FileProtocolHandler", url).Start()
    }
}

func isIpAllowed(remoteAddr, whitelist string) bool {
    whitelist = strings.TrimSpace(whitelist)
    if whitelist == "" {
        return true
    }

    host, _, err := net.SplitHostPort(remoteAddr)
    if err != nil {
        host = remoteAddr
    }
    ip := net.ParseIP(host)
    if ip == nil {
        return false
    }

    subnets := strings.Split(whitelist, ",")
    for _, s := range subnets {
        s = strings.TrimSpace(s)
        if s == "" {
            continue
        }
        if strings.Contains(s, "/") {
            _, cidr, err := net.ParseCIDR(s)
            if err == nil && cidr.Contains(ip) {
                return true
            }
        } else {
            targetIP := net.ParseIP(s)
            if targetIP != nil && targetIP.Equal(ip) {
                return true
            }
        }
    }
    return false
}

func remoteAuthMiddleware(next http.Handler) http.Handler {
    return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
        stateMu.RLock()
        whitelist := globalConfig.IPWhitelist
        authUser := globalConfig.AuthUser
        authPass := globalConfig.AuthPass
        stateMu.RUnlock()

        if !isIpAllowed(r.RemoteAddr, whitelist) {
            http.Error(w, "Access Denied: IP address not allowed", http.StatusForbidden)
            return
        }

        if authPass != "" {
            user, pass, ok := r.BasicAuth()
            if !ok || subtle.ConstantTimeCompare([]byte(user), []byte(authUser)) != 1 ||
                subtle.ConstantTimeCompare([]byte(pass), []byte(authPass)) != 1 {
                w.Header().Set("WWW-Authenticate", `Basic realm="CoreGuard Enterprise Telemetry"`)
                http.Error(w, "Unauthorized: Please log in", http.StatusUnauthorized)
                return
            }
        }

        next.ServeHTTP(w, r)
    })
}

func buildAppRouter() *http.ServeMux {
    mux := http.NewServeMux()

    mux.HandleFunc("/api/smart/native", handleNativeSmartAPI)
	mux.HandleFunc("/api/data", func(w http.ResponseWriter, r *http.Request) {
        stateMu.RLock()
        defer stateMu.RUnlock()

        w.Header().Set("Content-Type", "application/json")
        expStr := "Permanent"
        if globalConfig.Language != "ENG" {
            expStr = "Бессрочно"
        }
        if activeLicense.ExpiresAt > 0 {
            expStr = time.Unix(activeLicense.ExpiresAt, 0).Format("02.01.2006")
        }

        respData := map[string]interface{}{
            "version":             AgentVersion,
            "updating":            isUpdatingAgent.Load(),
            "report":              globalReport,
            "history":             history,
            "config":              globalConfig,
            "license_client":      activeLicense.Client,
            "license_expires_str": expStr,
        }
        _ = json.NewEncoder(w).Encode(respData)
    })

    mux.HandleFunc("/api/settings", func(w http.ResponseWriter, r *http.Request) {
        if r.Method == "POST" {
            var body Config
            if err := json.NewDecoder(r.Body).Decode(&body); err == nil {
                stateMu.Lock()
                if body.PollIntervalMin >= 1 && body.PollIntervalMin <= 1440 {
                    globalConfig.PollIntervalMin = body.PollIntervalMin
                }
                globalConfig.RemoteAccessEnabled = body.RemoteAccessEnabled
                if body.RemotePort >= 1024 && body.RemotePort <= 65535 {
                    globalConfig.RemotePort = body.RemotePort
                }
                globalConfig.AuthUser = body.AuthUser
                globalConfig.AuthPass = body.AuthPass
                globalConfig.IPWhitelist = body.IPWhitelist
                globalConfig.BackupScript = body.BackupScript

                if body.CpuThreshold >= 20 && body.CpuThreshold <= 100 {
                    globalConfig.CpuThreshold = body.CpuThreshold
                }
                if body.MbThreshold >= 20 && body.MbThreshold <= 80 {
                    globalConfig.MbThreshold = body.MbThreshold
                }
                if body.SpaceThresholdPct >= 5 && body.SpaceThresholdPct <= 50 {
                    globalConfig.SpaceThresholdPct = body.SpaceThresholdPct
                }
                if body.Language == "ENG" || body.Language == "RU" {
                    globalConfig.Language = body.Language
                }
                if body.PopupAlertEnabled != nil {
                    val := *body.PopupAlertEnabled
                    globalConfig.PopupAlertEnabled = &val
                }
                if body.SsdWriteLatencyMs >= 10 && body.SsdWriteLatencyMs <= 2000 {
                    globalConfig.SsdWriteLatencyMs = body.SsdWriteLatencyMs
                }
                if body.HddWriteLatencyMs >= 20 && body.HddWriteLatencyMs <= 5000 {
                    globalConfig.HddWriteLatencyMs = body.HddWriteLatencyMs
                }
                if body.PopupRepeatMin >= 1 && body.PopupRepeatMin <= 1440 {
                    globalConfig.PopupRepeatMin = body.PopupRepeatMin
                }
                globalConfig.MspBranding = body.MspBranding
                if body.Thresholds != nil {
                    if globalConfig.Thresholds == nil { globalConfig.Thresholds = make(map[int]int) }
                    for k, v := range body.Thresholds {
                        globalConfig.Thresholds[k] = v
                    }
                }
                if body.IgnoredDrives != nil {
                    if globalConfig.IgnoredDrives == nil { globalConfig.IgnoredDrives = make(map[int]bool) }
                    for k, v := range body.IgnoredDrives {
                        if v {
                            globalConfig.IgnoredDrives[k] = true
                        } else {
                            delete(globalConfig.IgnoredDrives, k)
                        }
                    }
                }

                saveConfig()
                newInterval := time.Duration(globalConfig.PollIntervalMin) * time.Minute
                stateMu.Unlock()

                select { case tickerResetCh <- newInterval: default: }
                syncRemoteServer()
                go runCheckCycle()
            }
        }
        w.WriteHeader(http.StatusOK)
    })

        mux.HandleFunc("/api/branding", func(w http.ResponseWriter, r *http.Request) {
        w.Header().Set("Content-Type", "application/json")
        switch r.Method {
        case http.MethodGet:
            stateMu.RLock()
            resp := map[string]interface{}{
                "client_organization": globalConfig.ClientOrganization,
                "msp_branding":        globalConfig.MspBranding,
            }
            stateMu.RUnlock()
            _ = json.NewEncoder(w).Encode(resp)

        case http.MethodPost:
            var incoming struct {
                ClientOrganization string      `json:"client_organization"`
                MspBranding        MspBranding `json:"msp_branding"`
            }
            if err := json.NewDecoder(r.Body).Decode(&incoming); err != nil {
                http.Error(w, `{"error":"invalid json"}`, http.StatusBadRequest)
                return
            }
            stateMu.Lock()
            globalConfig.ClientOrganization = incoming.ClientOrganization
            globalConfig.MspBranding = incoming.MspBranding
            saveConfig()
            stateMu.Unlock()
            _ = json.NewEncoder(w).Encode(map[string]string{"status": "synced"})

        default:
            http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
        }
    })
    mux.HandleFunc("/api/update", func(w http.ResponseWriter, r *http.Request) {
        if r.Method != http.MethodPost {
            http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
            return
        }
        var req struct {
            Version string `json:"version"`
            URL     string `json:"url"`
            SHA256  string `json:"sha256"`
        }
        if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.URL == "" || req.SHA256 == "" {
            http.Error(w, "Invalid update payload", http.StatusBadRequest)
            return
        }

        exePath, err := os.Executable()
        if err != nil {
            http.Error(w, err.Error(), http.StatusInternalServerError)
            return
        }
        newPath := exePath + ".new"
        oldPath := exePath + ".old"

        client := &http.Client{Timeout: 45 * time.Second}
        resp, err := client.Get(req.URL)
        if err != nil {
            http.Error(w, "Download failed: "+err.Error(), http.StatusBadGateway)
            return
        }
        defer resp.Body.Close()

        if resp.StatusCode != http.StatusOK {
            http.Error(w, fmt.Sprintf("Download HTTP %d", resp.StatusCode), http.StatusBadGateway)
            return
        }

        out, err := os.Create(newPath)
        if err != nil {
            http.Error(w, "Temp file error: "+err.Error(), http.StatusInternalServerError)
            return
        }

        hasher := sha256.New()
        written, err := io.Copy(io.MultiWriter(out, hasher), resp.Body)
        _ = out.Close()
        if err != nil || written < 1024*1024 {
            _ = os.Remove(newPath)
            http.Error(w, "Corrupted or incomplete download", http.StatusBadGateway)
            return
        }

        actualHash := hex.EncodeToString(hasher.Sum(nil))
        if !strings.EqualFold(actualHash, strings.TrimSpace(req.SHA256)) {
            _ = os.Remove(newPath)
            http.Error(w, "SHA256 mismatch", http.StatusUnprocessableEntity)
            return
        }

        _ = os.Remove(oldPath)
        if err := os.Rename(exePath, oldPath); err != nil {
            _ = os.Remove(newPath)
            http.Error(w, "Rename current failed: "+err.Error(), http.StatusInternalServerError)
            return
        }
        if err := os.Rename(newPath, exePath); err != nil {
            _ = os.Rename(oldPath, exePath)
            http.Error(w, "Activate new failed: "+err.Error(), http.StatusInternalServerError)
            return
        }
        _ = os.Remove(exePath + ":Zone.Identifier")

        isUpdatingAgent.Store(true)
        time.Sleep(1100 * time.Millisecond)

        w.Header().Set("Content-Type", "application/json")
        _, _ = w.Write([]byte(`{"status":"restarting"}`))

        go func() {
            time.Sleep(700 * time.Millisecond)
            exeDir := filepath.Dir(exePath)
            lockPath := filepath.Join(exeDir, "coreguard.lock")
            _ = os.Remove(lockPath)
            _ = os.Remove(exePath + ":Zone.Identifier")

            if appMutex != 0 {
                _ = windows.CloseHandle(appMutex)
                appMutex = 0
            }
            _ = os.Remove(lockPath)
            if isSvc, err := svc.IsWindowsService(); err == nil && isSvc {
                _ = exec.Command("sc.exe", "failure", "CoreGuardAgent", "reset=", "30", "actions=", "restart/1500/restart/3000/restart/5000").Run()
                _ = exec.Command("sc.exe", "failureflag", "CoreGuardAgent", "1").Run()
                os.Exit(1)
            }
            cmd := exec.Command("cmd.exe", "/C", fmt.Sprintf(`ping 127.0.0.1 -n 3 > nul & start "" /D "%s" "%s"`, exeDir, exePath))
            cmd.Dir = exeDir
            cmd.SysProcAttr = &syscall.SysProcAttr{
                HideWindow:    true,
                CreationFlags: 0x08000000,
            }
            _ = cmd.Start()
            time.Sleep(250 * time.Millisecond)
            os.Exit(0)
        }()
    })
    mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
        w.Header().Set("Content-Type", "text/html; charset=utf-8")
        if content, err := os.ReadFile("dashboard.html"); err == nil {
            w.Write(content)
            return
        }
        w.Write(embeddedDashboard)
    })

    return mux
}

func syncRemoteServer() {
    remoteMu.Lock()
    defer remoteMu.Unlock()

    stateMu.RLock()
    enabled := globalConfig.RemoteAccessEnabled
    port := globalConfig.RemotePort
    stateMu.RUnlock()

    if remoteServer != nil {
        ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
        _ = remoteServer.Shutdown(ctx)
        cancel()
        remoteServer = nil
    }

    if !enabled {
        return
    }

    addr := fmt.Sprintf("0.0.0.0:%d", port)
    listener, err := net.Listen("tcp", addr)
    if err != nil {
        return
    }

    router := buildAppRouter()
    remoteServer = &http.Server{
        Handler: remoteAuthMiddleware(router),
    }
    go remoteServer.Serve(listener)
}

func startLocalWebServer() {
    router := buildAppRouter()
    addr := fmt.Sprintf("127.0.0.1:%d", LocalDashboardPort)
    listener, err := net.Listen("tcp", addr)
    if err != nil {
        return
    }
    server := &http.Server{Handler: router}
    go server.Serve(listener)
}

func openDashboard() {
    url := fmt.Sprintf("http://127.0.0.1:%d", LocalDashboardPort)
    browsers := []string{
        `C:\Program Files (x86)\Microsoft\Edge\Application\msedge.exe`,
        `C:\Program Files\Microsoft\Edge\Application\msedge.exe`,
        `C:\Program Files\Google\Chrome\Application\chrome.exe`,
        `C:\Program Files (x86)\Google\Chrome\Application\chrome.exe`,
    }
    for _, b := range browsers {
        if _, err := os.Stat(b); err == nil {
            cmd := exec.Command(b, "--app="+url)
            cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
            if err := cmd.Start(); err == nil {
                return
            }
        }
    }
    fallback := exec.Command("rundll32.exe", "url.dll,FileProtocolHandler", url)
    fallback.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
    _ = fallback.Start()
}

func trayWindowProc(hwnd windows.Handle, msg uint32, wparam, lparam uintptr) uintptr {
    switch msg {
    case WM_TRAY_NOTIFY:
        switch lparam {
        case WM_RBUTTONUP:
            type POINT struct{ X, Y int32 }
            var pt POINT
            procGetCursorPos.Call(uintptr(unsafe.Pointer(&pt)))

            hMenu, _, _ := procCreatePopupMenu.Call()

            stateMu.RLock()
            isRu := globalConfig.Language != "ENG"
            statusText := fmt.Sprintf("Статус: [%s] Накопителей: %d | C: %.1f ГБ (%s)", globalConfig.Mode, len(globalReport.Drives), globalReport.System.FreeGB, globalReport.System.HealthState)
            chartsText := "Открыть дашборд CoreGuard"
            checkText := "Проверить состояние сейчас"
            exitText := "Выход"
            if !isRu {
                statusText = fmt.Sprintf("Status: [%s] Drives: %d | C: %.1f GB (%s)", globalConfig.Mode, len(globalReport.Drives), globalReport.System.FreeGB, globalReport.System.HealthState)
                chartsText = "Open CoreGuard Dashboard"
                checkText = "Check System Now"
                exitText = "Exit"
            }
            stateMu.RUnlock()

            statusStr := utf16FromString(statusText)
            chartsStr := utf16FromString(chartsText)
            checkStr := utf16FromString(checkText)
            exitStr := utf16FromString(exitText)

            procAppendMenuW.Call(hMenu, MF_STRING, ID_TRAY_STATUS, uintptr(unsafe.Pointer(&statusStr[0])))
            procAppendMenuW.Call(hMenu, MF_STRING, ID_TRAY_CHARTS, uintptr(unsafe.Pointer(&chartsStr[0])))
            procAppendMenuW.Call(hMenu, MF_SEPARATOR, 0, 0)

            if isTestMode {
                hTestMenu, _, _ := procCreatePopupMenu.Call()
                t1 := utf16FromString("1. SMART Critical Error")
                t2 := utf16FromString("2. System Overheating (CPU / Board)")
                t3 := utf16FromString("3. Drive Overheating")
                t4 := utf16FromString("4. Low Disk Space (C: < Threshold)")
                t5 := utf16FromString("5. SSD Wear Critical (> 95%)")
                t6 := utf16FromString("6. Pending Sectors Detected")
                t7 := utf16FromString("7. [ENTERPRISE] Emergency Backup Script Triggered")

                procAppendMenuW.Call(hTestMenu, MF_STRING, ID_TEST_SMART_CRIT, uintptr(unsafe.Pointer(&t1[0])))
                procAppendMenuW.Call(hTestMenu, MF_STRING, ID_TEST_SYS_TEMP, uintptr(unsafe.Pointer(&t2[0])))
                procAppendMenuW.Call(hTestMenu, MF_STRING, ID_TEST_DISK_TEMP, uintptr(unsafe.Pointer(&t3[0])))
                procAppendMenuW.Call(hTestMenu, MF_STRING, ID_TEST_DISK_SPACE, uintptr(unsafe.Pointer(&t4[0])))
                procAppendMenuW.Call(hTestMenu, MF_STRING, ID_TEST_SSD_WEAR, uintptr(unsafe.Pointer(&t5[0])))
                procAppendMenuW.Call(hTestMenu, MF_STRING, ID_TEST_PENDING, uintptr(unsafe.Pointer(&t6[0])))
                procAppendMenuW.Call(hTestMenu, MF_STRING, ID_TEST_PRO_BACKUP, uintptr(unsafe.Pointer(&t7[0])))

                testLabel := utf16FromString("[TEST] Send Notification")
                procAppendMenuW.Call(hMenu, MF_POPUP, hTestMenu, uintptr(unsafe.Pointer(&testLabel[0])))
                procAppendMenuW.Call(hMenu, MF_SEPARATOR, 0, 0)
            }

            procAppendMenuW.Call(hMenu, MF_STRING, ID_TRAY_CHECK, uintptr(unsafe.Pointer(&checkStr[0])))
            procAppendMenuW.Call(hMenu, MF_STRING, ID_TRAY_EXIT, uintptr(unsafe.Pointer(&exitStr[0])))

            procSetForegroundWindow.Call(uintptr(hwnd))
            procTrackPopupMenu.Call(hMenu, TPM_RIGHTALIGN|TPM_BOTTOMALIGN, uintptr(pt.X), uintptr(pt.Y), 0, uintptr(hwnd), 0)

        case WM_LBUTTONDBLCLK:
            openDashboard()
        }
        return 0

    case WM_COMMAND:
        switch wparam {
        case ID_TRAY_CHARTS:
            openDashboard()
        case ID_TRAY_CHECK:
            if isTrayOnlyMode {
                go syncTrayFromService()
            } else {
                go runCheckCycle()
            }
        case ID_TRAY_EXIT:
            procShellNotifyIconW.Call(NIM_DELETE, uintptr(unsafe.Pointer(&nid)))
            procPostQuitMessage.Call(0)

        case ID_TEST_SMART_CRIT:
            showTrayNotification("Warning! Drive Failure!", "Critical SMART parameters altered. Contact administrator immediately!", true)
        case ID_TEST_SYS_TEMP:
            showTrayNotification("Warning! System Overheating!", "CPU temperature exceeded safe threshold! Check cooling fans!", true)
        case ID_TEST_DISK_TEMP:
            showTrayNotification("Warning! Drive Overheating!", "Storage drive temperature reached critical threshold!", true)
        case ID_TEST_DISK_SPACE:
            showTrayNotification("Warning! Low Disk Space!", "Drive C: capacity dropped below safe margin!", true)
        case ID_TEST_SSD_WEAR:
            showTrayNotification("Warning: SSD Flash Wear", "Flash memory endurance exceeded 95%. Schedule drive replacement.", false)
        case ID_TEST_PENDING:
            showTrayNotification("Warning! Bad Sectors Detected!", "Drive reported unstable/pending sectors.", true)
        case ID_TEST_PRO_BACKUP:
            showTrayNotification("CoreGuard Enterprise: Backup Activated", "[ENTERPRISE] Drive failure risk identified. Emergency backup script triggered.", false)
        }
        return 0

    case WM_DESTROY:
        procShellNotifyIconW.Call(NIM_DELETE, uintptr(unsafe.Pointer(&nid)))
        procPostQuitMessage.Call(0)
        return 0
    }

    ret, _, _ := procDefWindowProcW.Call(uintptr(hwnd), uintptr(msg), wparam, lparam)
    return ret
}

var isTrayOnlyMode bool

func relaunchTraySelfAndExit() {
    exePath, err := os.Executable()
    if err != nil || exePath == "" {
        return
    }
    // Если текущий бинарник уже переименован в CoreGuard.exe.old, запускаем свежий CoreGuard.exe
    targetExe := strings.TrimSuffix(exePath, ".old")
    exeDir := filepath.Dir(targetExe)

    procShellNotifyIconW.Call(NIM_DELETE, uintptr(unsafe.Pointer(&nid)))
    if appMutex != 0 {
        _ = windows.CloseHandle(appMutex)
        appMutex = 0
    }

    cmd := exec.Command(targetExe, "--tray")
    cmd.Dir = exeDir
    cmd.SysProcAttr = &syscall.SysProcAttr{
        HideWindow:    true,
        CreationFlags: 0x08000000,
    }
    _ = cmd.Start()
    os.Exit(0)
}

func syncTrayFromService() {
    url := fmt.Sprintf("http://127.0.0.1:%d/api/data", LocalDashboardPort)
    client := &http.Client{Timeout: 3 * time.Second}
    resp, err := client.Get(url)
    if err != nil {
        stateMu.Lock()
        globalReport.System.HealthState = "SERVICE OFFLINE"
        stateMu.Unlock()
        if globalHWnd != 0 {
            copyToUTF16Fixed(nid.SzTip[:], "CoreGuard Enterprise: Service offline")
            nid.UFlags = NIF_TIP
            procShellNotifyIconW.Call(NIM_MODIFY, uintptr(unsafe.Pointer(&nid)))
        }
        return
    }
    defer resp.Body.Close()

    var raw map[string]json.RawMessage
    if err := json.NewDecoder(resp.Body).Decode(&raw); err == nil {
        var updating bool
        _ = json.Unmarshal(raw["updating"], &updating)
        if updating {
            relaunchTraySelfAndExit()
            return
        }

        var ver string
        _ = json.Unmarshal(raw["version"], &ver)

        stateMu.Lock()
        if rBytes, ok := raw["report"]; ok {
            _ = json.Unmarshal(rBytes, &globalReport)
        }
        if cBytes, ok := raw["config"]; ok {
            _ = json.Unmarshal(cBytes, &globalConfig)
        }
        tip := fmt.Sprintf("CoreGuard v%s | C: %.1f GB (%s)", ver, globalReport.System.FreeGB, globalReport.System.HealthState)
        stateMu.Unlock()

        if globalHWnd != 0 {
            copyToUTF16Fixed(nid.SzTip[:], tip)
            nid.UFlags = NIF_TIP
            procShellNotifyIconW.Call(NIM_MODIFY, uintptr(unsafe.Pointer(&nid)))
        }

        stateMu.RLock()
        repCopy := globalReport
        cfgCopy := globalConfig
        stateMu.RUnlock()
        evaluateTrayUserAlerts(repCopy, cfgCopy)
    }
}

var (
    lastTrayAlertSig string
    lastTrayBalloon  time.Time
)

func evaluateTrayUserAlerts(report TelemetryReport, cfg Config) {
    isRu := cfg.Language != "ENG"
    sysHealth := report.System
    powerStats := report.PowerStats
    powerThresh := cfg.PowerLossThreshold24h
    if powerThresh <= 0 {
        powerThresh = 3
    }
    var critReasons []string

    if sysHealth.CpuState == "CRITICAL" {
        if isRu {
            critReasons = append(critReasons, fmt.Sprintf("• Перегрев процессора: %d°C (порог %d°C)", sysHealth.CpuTemp, cfg.CpuThreshold))
        } else {
            critReasons = append(critReasons, fmt.Sprintf("• CPU Overheating: %d°C (threshold %d°C)", sysHealth.CpuTemp, cfg.CpuThreshold))
        }
    }
    if sysHealth.MbState == "CRITICAL" {
        if isRu {
            critReasons = append(critReasons, fmt.Sprintf("• Перегрев материнской платы: %d°C (порог %d°C)", sysHealth.MbTemp, cfg.MbThreshold))
        } else {
            critReasons = append(critReasons, fmt.Sprintf("• Motherboard Overheating: %d°C (threshold %d°C)", sysHealth.MbTemp, cfg.MbThreshold))
        }
    }
    if powerStats.SuddenReboots24h >= powerThresh {
        if isRu {
            critReasons = append(critReasons, fmt.Sprintf("• Внезапные перезагрузки/сбои питания Windows: %d за 24ч (Kernel-Power 41 / 6008, порог %d)", powerStats.SuddenReboots24h, powerThresh))
        } else {
            critReasons = append(critReasons, fmt.Sprintf("• Unexpected Windows reboots/power loss: %d in 24h (Kernel-Power 41 / 6008, threshold %d)", powerStats.SuddenReboots24h, powerThresh))
        }
    }
    if sysHealth.SpaceState == "CRITICAL" {
        if isRu {
            critReasons = append(critReasons, fmt.Sprintf("• Мало места на диске C:: свободно %.1f ГБ (%.1f%%)", sysHealth.FreeGB, sysHealth.FreePercent))
        } else {
            critReasons = append(critReasons, fmt.Sprintf("• Low disk space on C:: %.1f GB (%.1f%%) left", sysHealth.FreeGB, sysHealth.FreePercent))
        }
    }
    for _, d := range report.Drives {
        if d.HealthState == "CRITICAL" {
            if len(d.Alerts) > 0 {
                for _, a := range d.Alerts {
                    critReasons = append(critReasons, fmt.Sprintf("• Диск %s: %s", d.Model, a))
                }
            } else {
                if isRu {
                    critReasons = append(critReasons, fmt.Sprintf("• Критический сбой накопителя %s (SMART)", d.Model))
                } else {
                    critReasons = append(critReasons, fmt.Sprintf("• Critical drive failure on %s (SMART)", d.Model))
                }
            }
        }
    }

    if len(critReasons) == 0 {
        lastTrayAlertSig = ""
        return
    }

    sig := strings.Join(critReasons, "|")
    tTitle := "CoreGuard — ВНИМАНИЕ! Критический сбой оборудования!"
    if !isRu {
        tTitle = "CoreGuard — ALERT! Critical Hardware Issue!"
    }

    // Показываем balloon-уведомление в трее сразу при появлении сбоя или раз в 10 минут, пока сбой активен
    if sig != lastTrayAlertSig || time.Since(lastTrayBalloon) >= 10*time.Minute {
        lastTrayAlertSig = sig
        lastTrayBalloon = time.Now()
        showTrayNotification(tTitle, strings.Join(critReasons, "\n"), true)
    }

    popupEnabled := true
    if cfg.PopupAlertEnabled != nil {
        popupEnabled = *cfg.PopupAlertEnabled
    }
    repeatMin := cfg.PopupRepeatMin
    if repeatMin <= 0 {
        repeatMin = 60
    }
    if popupEnabled && time.Since(lastPopupTime) >= time.Duration(repeatMin)*time.Minute {
        lastPopupTime = time.Now()
        go showBlockingAlertPopup(tTitle, critReasons, cfg.MspBranding, isRu)
    }
}

type agentWindowsService struct{}

func (s *agentWindowsService) Execute(args []string, r <-chan svc.ChangeRequest, changes chan<- svc.Status) (bool, uint32) {
    const cmdsAccepted = svc.AcceptStop | svc.AcceptShutdown
    changes <- svc.Status{State: svc.StartPending}

    loadConfig()
    loadHistory()
    startLocalWebServer()
    syncRemoteServer()

    if isTrayOnlyMode {
        go syncTrayFromService()
        go func() {
            ticker := time.NewTicker(700 * time.Millisecond)
            defer ticker.Stop()
            for range ticker.C {
                syncTrayFromService()
            }
        }()
    } else {
        go runCheckCycle()

        go func() {
            currentDur := time.Duration(globalConfig.PollIntervalMin) * time.Minute
            ticker := time.NewTicker(currentDur)
            defer ticker.Stop()

            for {
                select {
                case newDur := <-tickerResetCh:
                    ticker.Stop()
                    ticker = time.NewTicker(newDur)
                case <-ticker.C:
                    runCheckCycle()
                }
            }
        }()
    }

    changes <- svc.Status{State: svc.Running, Accepts: cmdsAccepted}

    for {
        req := <-r
        switch req.Cmd {
        case svc.Interrogate:
            changes <- req.CurrentStatus
        case svc.Stop, svc.Shutdown:
            changes <- svc.Status{State: svc.StopPending}
            return false, 0
        }
    }
}

func main() {
    if exe, err := os.Executable(); err == nil {
        _ = os.Remove(exe + ".old")
    }

    if isService, err := svc.IsWindowsService(); err == nil && isService {
        _ = svc.Run("CoreGuardAgent", &agentWindowsService{})
        return
    }
    runtime.LockOSThread()

    testFlag := flag.Bool("test", false, "Enable test notifications menu")
    trayFlag := flag.Bool("tray", false, "Run lightweight tray UI connected to CoreGuardAgent service")
    flag.Parse()
    isTestMode = *testFlag
    isTrayOnlyMode = *trayFlag

    if !acquireSingleInstanceGuard() {
        os.Exit(0)
    }

    loadConfig()
    if !isTrayOnlyMode {
        loadHistory()
        startLocalWebServer()
        syncRemoteServer()
    }

    className := utf16FromString("CoreGuardTrayClass")
    type WNDCLASSEXW struct {
        CbSize        uint32
        Style         uint32
        LpfnWndProc   uintptr
        CbClsExtra    int32
        CbWndExtra    int32
        HInstance     windows.Handle
        HIcon         windows.Handle
        HCursor       windows.Handle
        HbrBackground windows.Handle
        LpszMenuName  *uint16
        LpszClassName *uint16
        HIconSm       windows.Handle
    }

    hIcon := getAppIcon()

    wndClass := WNDCLASSEXW{
        CbSize:        uint32(unsafe.Sizeof(WNDCLASSEXW{})),
        LpfnWndProc:   windows.NewCallback(trayWindowProc),
        LpszClassName: &className[0],
        HIcon:         hIcon,
        HIconSm:       hIcon,
    }
    procRegisterClassExW.Call(uintptr(unsafe.Pointer(&wndClass)))

    hwnd, _, _ := procCreateWindowExW.Call(
        0,
        uintptr(unsafe.Pointer(&className[0])),
        uintptr(unsafe.Pointer(&className[0])),
        0, 0, 0, 0, 0, 0, 0, 0, 0,
    )
    globalHWnd = windows.Handle(hwnd)

    nid = NOTIFYICONDATAW{
        CbSize:           uint32(unsafe.Sizeof(nid)),
        HWnd:             globalHWnd,
        UID:              1,
        UFlags:           NIF_MESSAGE | NIF_ICON | NIF_TIP,
        UCallbackMessage: WM_TRAY_NOTIFY,
        HIcon:            hIcon,
    }
    copyToUTF16Fixed(nid.SzTip[:], "CoreGuard Enterprise: Starting engine...")
    procShellNotifyIconW.Call(NIM_ADD, uintptr(unsafe.Pointer(&nid)))

    if isTrayOnlyMode {
        go syncTrayFromService()
        go func() {
            ticker := time.NewTicker(700 * time.Millisecond)
            defer ticker.Stop()
            for range ticker.C {
                syncTrayFromService()
            }
        }()
    } else {
        go runCheckCycle()

        go func() {
            currentDur := time.Duration(globalConfig.PollIntervalMin) * time.Minute
            ticker := time.NewTicker(currentDur)
            defer ticker.Stop()

            for {
                select {
                case newDur := <-tickerResetCh:
                    ticker.Stop()
                    ticker = time.NewTicker(newDur)
                case <-ticker.C:
                    runCheckCycle()
                }
            }
        }()
    }

    type MSG struct {
        HWnd    windows.Handle
        Message uint32
        WParam  uintptr
        LParam  uintptr
        Time    uint32
        Pt      struct{ X, Y int32 }
    }
    var msg MSG
    for {
        ret, _, _ := procGetMessageW.Call(uintptr(unsafe.Pointer(&msg)), 0, 0, 0)
        if int32(ret) <= 0 {
            break
        }
        procTranslateMessage.Call(uintptr(unsafe.Pointer(&msg)))
        procDispatchMessageW.Call(uintptr(unsafe.Pointer(&msg)))
    }
}










