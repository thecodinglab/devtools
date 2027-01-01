# Runs a program in a terminal of its own and copies what it writes and
# reads: devtools pair asks its question only in one. It ends with the
# program, or with its own input. TERMINAL_SIZE="<cols> <rows>" gives the
# terminal a size.
import fcntl, os, pty, select, signal, struct, sys, termios

pid, master = pty.fork()
size = os.environ.get("TERMINAL_SIZE")
if pid == 0:
    if size:
        cols, rows = map(int, size.split())
        fcntl.ioctl(0, termios.TIOCSWINSZ, struct.pack("HHHH", rows, cols, 0, 0))
    os.execv(sys.argv[1], sys.argv[1:])
while True:
    ready = select.select([master, 0], [], [])[0]
    if 0 in ready:
        typed = os.read(0, 4096)
        if not typed:
            os.kill(pid, signal.SIGHUP)
            break
        os.write(master, typed)
    if master in ready:
        try:
            shown = os.read(master, 65536)
        except OSError:
            shown = b""
        if not shown:
            break
        os.write(1, shown)
sys.exit(os.waitstatus_to_exitcode(os.waitpid(pid, 0)[1]))
