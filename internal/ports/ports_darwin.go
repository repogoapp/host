//go:build darwin && cgo

package ports

/*
#include <arpa/inet.h>
#include <libproc.h>
#include <stdlib.h>
#include <string.h>
#include <sys/proc_info.h>
#include <unistd.h>

typedef struct {
	int pid, port;
	char command[2 * MAXCOMLEN + 1];
	char cwd[MAXPATHLEN];
} row;

// listening fills out with this user's listening TCP sockets, one row per pid
// and port: IPv4 and IPv6 both report it.
static int listening(row *out, int max) {
	int size = proc_listpids(PROC_UID_ONLY, getuid(), NULL, 0) + 64 * sizeof(pid_t);
	pid_t *pids = malloc(size);
	int n = proc_listpids(PROC_UID_ONLY, getuid(), pids, size) / (int)sizeof(pid_t);
	int found = 0;
	for (int i = 0; i < n && found < max; i++) {
		int bytes = proc_pidinfo(pids[i], PROC_PIDLISTFDS, 0, NULL, 0);
		if (bytes <= 0) continue;
		bytes += 32 * sizeof(struct proc_fdinfo);
		struct proc_fdinfo *fds = malloc(bytes);
		bytes = proc_pidinfo(pids[i], PROC_PIDLISTFDS, 0, fds, bytes);
		int first = found;
		for (int f = 0; f < bytes / (int)sizeof(*fds) && found < max; f++) {
			struct socket_fdinfo s;
			if (fds[f].proc_fdtype != PROX_FDTYPE_SOCKET ||
				proc_pidfdinfo(pids[i], fds[f].proc_fd, PROC_PIDFDSOCKETINFO, &s, sizeof(s)) < (int)sizeof(s) ||
				s.psi.soi_kind != SOCKINFO_TCP || s.psi.soi_proto.pri_tcp.tcpsi_state != TSI_S_LISTEN) continue;
			int port = ntohs((uint16_t)s.psi.soi_proto.pri_tcp.tcpsi_ini.insi_lport);
			int known = port == 0;
			for (int k = first; k < found; k++) known |= out[k].port == port;
			if (known) continue;
			out[found].pid = pids[i];
			out[found++].port = port;
		}
		free(fds);
		if (found == first) continue;
		struct proc_vnodepathinfo cwd = {0};
		proc_pidinfo(pids[i], PROC_PIDVNODEPATHINFO, 0, &cwd, sizeof(cwd));
		for (int k = first; k < found; k++) {
			proc_name(pids[i], out[k].command, sizeof(out[k].command));
			strlcpy(out[k].cwd, cwd.pvi_cdir.vip_path, sizeof(out[k].cwd));
		}
	}
	free(pids);
	return found;
}
*/
import "C"

import "context"

// maxListeners bounds one read; a busy machine has under a hundred.
const maxListeners = 1024

// listPlatformPorts asks the kernel for each of this user's processes, which
// takes a few ms where starting lsof takes seventy.
func listPlatformPorts(context.Context) []listener {
	rows := make([]C.row, maxListeners)
	out := make([]listener, C.listening(&rows[0], maxListeners))
	for i := range out {
		r := &rows[i]
		out[i] = listener{port: int(r.port), pid: int(r.pid), command: C.GoString(&r.command[0]), cwd: C.GoString(&r.cwd[0])}
	}
	return out
}
