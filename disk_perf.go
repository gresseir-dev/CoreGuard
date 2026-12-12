// CoreGuard Enterprise - Windows PhysicalDisk Latency & Queue Monitor (GPLv3)
package main

import (
	"fmt"
	"math"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	modPdh                        = windows.NewLazySystemDLL("pdh.dll")
	procPdhOpenQueryW             = modPdh.NewProc("PdhOpenQueryW")
	procPdhAddEnglishCounterW     = modPdh.NewProc("PdhAddEnglishCounterW")
	procPdhCollectQueryData       = modPdh.NewProc("PdhCollectQueryData")
	procPdhGetFormattedCounterArr = modPdh.NewProc("PdhGetFormattedCounterArrayW")
	procPdhCloseQuery             = modPdh.NewProc("PdhCloseQuery")
)

const (
	pdhFmtDouble   = 0x00000200
	pdhMoreData    = 0x800007D2
	pdhCstatusValid = 0x00000000
)

type pdhFmtCounterValueDouble struct {
	CStatus     uint32
	DoubleValue float64
}

type pdhFmtCounterValueItemDouble struct {
	SzName   *uint16
	FmtValue pdhFmtCounterValueDouble
}

type DiskPerfMetric struct {
	ReadLatencyMs  float64
	WriteLatencyMs float64
	QueueLength    float64
}

var (
	latencyStreakMu sync.Mutex
	latencyStreaks  = make(map[string]int)
)

func collectPdhWildcard(counterPath string) map[string]float64 {
	res := make(map[string]float64)
	if err := modPdh.Load(); err != nil {
		return res
	}

	var hQuery uintptr
	r, _, _ := procPdhOpenQueryW.Call(0, 0, uintptr(unsafe.Pointer(&hQuery)))
	if r != 0 || hQuery == 0 {
		return res
	}
	defer procPdhCloseQuery.Call(hQuery)

	pathPtr, _ := windows.UTF16PtrFromString(counterPath)
	var hCounter uintptr
	r, _, _ = procPdhAddEnglishCounterW.Call(hQuery, uintptr(unsafe.Pointer(pathPtr)), 0, uintptr(unsafe.Pointer(&hCounter)))
	if r != 0 || hCounter == 0 {
		return res
	}

	// Для rate/average счётчиков PDH требуется два сбора с небольшой паузой
	procPdhCollectQueryData.Call(hQuery)
	time.Sleep(250 * time.Millisecond)
	r, _, _ = procPdhCollectQueryData.Call(hQuery)
	if r != 0 {
		return res
	}

	var bufSize uint32
	var itemCount uint32
	r, _, _ = procPdhGetFormattedCounterArr.Call(
		hCounter,
		pdhFmtDouble,
		uintptr(unsafe.Pointer(&bufSize)),
		uintptr(unsafe.Pointer(&itemCount)),
		0,
	)
	if r != pdhMoreData || bufSize == 0 {
		return res
	}

	buf := make([]byte, bufSize)
	r, _, _ = procPdhGetFormattedCounterArr.Call(
		hCounter,
		pdhFmtDouble,
		uintptr(unsafe.Pointer(&bufSize)),
		uintptr(unsafe.Pointer(&itemCount)),
		uintptr(unsafe.Pointer(&buf[0])),
	)
	if r != 0 || itemCount == 0 {
		return res
	}

	itemSize := unsafe.Sizeof(pdhFmtCounterValueItemDouble{})
	for i := uint32(0); i < itemCount; i++ {
		item := (*pdhFmtCounterValueItemDouble)(unsafe.Pointer(&buf[uintptr(i)*itemSize]))
		if item.SzName == nil || item.FmtValue.CStatus != pdhCstatusValid {
			continue
		}
		name := syscall.UTF16ToString((*[256]uint16)(unsafe.Pointer(item.SzName))[:])
		if name == "_Total" {
			continue
		}
		val := item.FmtValue.DoubleValue
		if math.IsNaN(val) || math.IsInf(val, 0) || val < 0 {
			val = 0
		}
		res[name] = val
	}
	return res
}

func parsePhysicalDiskIndex(instanceName string) (int, bool) {
	fields := strings.Fields(instanceName)
	if len(fields) == 0 {
		return 0, false
	}
	idx, err := strconv.Atoi(fields[0])
	if err != nil {
		return 0, false
	}
	return idx, true
}

// QueryPhysicalDiskPerformance возвращает метрики задержек (мс) и очереди по индексу PhysicalDrive
func QueryPhysicalDiskPerformance() map[int]DiskPerfMetric {
	out := make(map[int]DiskPerfMetric)
	writeSec := collectPdhWildcard(`\PhysicalDisk(*)\Avg. Disk sec/Write`)
	readSec := collectPdhWildcard(`\PhysicalDisk(*)\Avg. Disk sec/Read`)
	queueLen := collectPdhWildcard(`\PhysicalDisk(*)\Current Disk Queue Length`)

	for inst, wVal := range writeSec {
		idx, ok := parsePhysicalDiskIndex(inst)
		if !ok {
			continue
		}
		m := out[idx]
		m.WriteLatencyMs = math.Round(wVal*10000.0) / 10.0
		if rVal, exists := readSec[inst]; exists {
			m.ReadLatencyMs = math.Round(rVal*10000.0) / 10.0
		}
		if qVal, exists := queueLen[inst]; exists {
			m.QueueLength = math.Round(qVal*10.0) / 10.0
		}
		out[idx] = m
	}
	return out
}

// UpdateDriveLatencyStreak обновляет счётчик подряд идущих замеров с высокой задержкой записи
func UpdateDriveLatencyStreak(index int, model string, exceeded bool) int {
	latencyStreakMu.Lock()
	defer latencyStreakMu.Unlock()
	key := fmt.Sprintf("%d|%s", index, model)
	if exceeded {
		latencyStreaks[key]++
	} else {
		latencyStreaks[key] = 0
	}
	return latencyStreaks[key]
}