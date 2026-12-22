import socket, sys, threading, time
port = int(sys.argv[1]); mode = sys.argv[2] if len(sys.argv) > 2 else "silent"
s = socket.socket(); s.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
s.bind(("127.0.0.1", port)); s.listen(5)
print("listening", port, flush=True)
c, a = s.accept()
print("conn from", a, flush=True)
c.settimeout(40)
data = b""
t0 = time.time()
try:
    while time.time() - t0 < 40:
        b = c.recv(65536)
        if not b: print("closed by peer", flush=True); break
        data += b
        print("recv %d: %s" % (len(b), b.hex()[:400]), flush=True)
        if mode == "echo" and data:
            c.sendall(data); data = b""
except socket.timeout:
    print("timeout", flush=True)
print("total", len(data), flush=True)
