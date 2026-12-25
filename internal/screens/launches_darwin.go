//go:build darwin && cgo

package screens

/*
#include <libproc.h>
#include <stdlib.h>
#include <unistd.h>
*/
import "C"

import (
	"path/filepath"
	"strings"
	"unsafe"
)

// runningApp is the folder of the app a process runs, "" when it's gone.
func runningApp(pid int) string {
	path := make([]C.char, C.PROC_PIDPATHINFO_MAXSIZE)
	if pid <= 0 || C.proc_pidpath(C.int(pid), unsafe.Pointer(&path[0]), C.uint32_t(len(path))) <= 0 {
		return ""
	}
	return filepath.Dir(C.GoString(&path[0]))
}

// launches is each running simulator app's folder and when it started, in
// ms. A simulator's apps are this Mac's own processes.
func launches() map[string]int64 {
	out := map[string]int64{}
	uid := C.uint32_t(C.getuid())
	pids := make([]C.pid_t, C.proc_listpids(C.PROC_UID_ONLY, uid, nil, 0)/C.sizeof_pid_t+64)
	n := C.proc_listpids(C.PROC_UID_ONLY, uid, unsafe.Pointer(&pids[0]), C.int(len(pids)*C.sizeof_pid_t)) / C.sizeof_pid_t
	path := make([]C.char, C.PROC_PIDPATHINFO_MAXSIZE)
	for _, pid := range pids[:max(n, 0)] {
		if C.proc_pidpath(pid, unsafe.Pointer(&path[0]), C.uint32_t(len(path))) <= 0 {
			continue
		}
		app := filepath.Dir(C.GoString(&path[0]))
		if !strings.HasSuffix(app, ".app") || !strings.Contains(app, "/CoreSimulator/Devices/") {
			continue
		}
		var info C.struct_proc_bsdinfo
		if C.proc_pidinfo(pid, C.PROC_PIDTBSDINFO, 0, unsafe.Pointer(&info), C.sizeof_struct_proc_bsdinfo) == C.sizeof_struct_proc_bsdinfo {
			out[app] = int64(info.pbi_start_tvsec)*1000 + int64(info.pbi_start_tvusec)/1000
		}
	}
	return out
}
