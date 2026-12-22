"""客户端 <-> 服务端 中间人抓包（按帧切分，避免 recv 拆包导致漏帧）。

用法: python3 mitm.py <proxy_port> <real_port> [seconds]
每条记录格式: 时间 方向 帧长 hex（一帧一行，已按 [u32 LE len] 边界切好）
"""
import socket, sys, threading, time

pport = int(sys.argv[1]); rport = int(sys.argv[2])
dur = float(sys.argv[3]) if len(sys.argv) > 3 else 30.0
lock = threading.Lock()
cid_seq = 0

class Framer:
    """按 [u32 LE 长度][payload] 切帧；不完整时留在缓冲里等下一批。"""
    def __init__(self, tag, cid):
        self.buf = b""
        self.tag = tag
        self.cid = cid
    def feed(self, b):
        self.buf += b
        while len(self.buf) >= 4:
            n = int.from_bytes(self.buf[:4], "little")
            if len(self.buf) < 4 + n:
                break
            payload = self.buf[4:4 + n]
            self.buf = self.buf[4 + n:]
            with lock:
                print("%s #%02d %s %4d %s" % (time.strftime("%H:%M:%S") + ".%03d" % (int(time.time() * 1000) % 1000), self.cid,
                                             self.tag, len(payload), payload.hex()), flush=True)

def pipe(src, dst, fr):
    try:
        while True:
            b = src.recv(65536)
            if not b:
                with lock:
                    print("%s #%02d %s EOF" % (time.strftime("%H:%M:%S") + ".%03d" % (int(time.time() * 1000) % 1000), fr.cid, fr.tag), flush=True)
                break
            fr.feed(b)
            dst.sendall(b)
    except OSError:
        pass
    finally:
        try:
            dst.shutdown(socket.SHUT_WR)
        except OSError:
            pass

srv = socket.socket(); srv.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
srv.bind(("127.0.0.1", pport)); srv.listen(16)
print("proxy %d -> %d" % (pport, rport), flush=True)
t_end = time.time() + dur
while time.time() < t_end:
    srv.settimeout(max(0.2, t_end - time.time()))
    try:
        c, a = srv.accept()
    except socket.timeout:
        break
    cid_seq += 1
    try:
        s = socket.create_connection(("127.0.0.1", rport), timeout=5)
    except OSError as e:
        print("dial fail", e, flush=True)
        c.close()
        continue
    print("%s #%02d open from %s" % (time.strftime("%H:%M:%S"), cid_seq, a), flush=True)
    threading.Thread(target=pipe, args=(c, s, Framer("C>S", cid_seq)), daemon=True).start()
    threading.Thread(target=pipe, args=(s, c, Framer("S>C", cid_seq)), daemon=True).start()
print("proxy exit", flush=True)
