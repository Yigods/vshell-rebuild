import socket,threading
s=socket.socket(); s.setsockopt(socket.SOL_SOCKET,socket.SO_REUSEADDR,1); s.bind(("127.0.0.1",38232)); s.listen(20)
print("echo ready", flush=True)
def h(c):
    try:
        d=c.recv(4096)
        if d: c.sendall(("ECHO:"+d.decode("utf-8","replace")).encode())
    finally: c.close()
while True:
    c,_=s.accept(); threading.Thread(target=h,args=(c,),daemon=True).start()
