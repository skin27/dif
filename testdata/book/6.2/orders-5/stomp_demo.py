"""Send an order to DIF's served queue orders over STOMP and wait for it on
the served topic failed-charges. Standard library only.
Usage: python stomp_demo.py  (DIF_STOMP_PASSWORD must be set)"""
import os
import socket

def frame(command, headers, body=""):
    lines = [command] + [f"{k}:{v}" for k, v in headers.items()]
    return ("\n".join(lines) + "\n\n" + body + "\0").encode()

def read_frame(sock, buf=b""):
    while b"\0" not in buf:
        chunk = sock.recv(4096)
        if not chunk:
            raise ConnectionError("connection closed")
        buf += chunk
    raw, rest = buf.split(b"\0", 1)
    head, _, body = raw.decode().lstrip("\r\n").partition("\n\n")
    command, *header_lines = head.splitlines()
    return command, dict(h.split(":", 1) for h in header_lines), body, rest

sock = socket.create_connection(("127.0.0.1", 61613))
sock.sendall(frame("CONNECT", {"accept-version": "1.2", "host": "dif", "login": "finance",
                               "passcode": os.environ["DIF_STOMP_PASSWORD"]}))
command, _, _, rest = read_frame(sock)
print(command)
sock.sendall(frame("SUBSCRIBE", {"id": "1", "destination": "/topic/failed-charges", "ack": "auto"}))
order = '{"orderId":"PO-2001","customer":"ACME","priority":"normal","lines":[{"sku":"MUG-3","qty":1}]}'
sock.sendall(frame("SEND", {"destination": "/queue/orders", "content-type": "application/json", "receipt": "r1"}, order))
while True:
    command, headers, body, rest = read_frame(sock, rest)
    if command == "RECEIPT":
        print("RECEIPT", headers.get("receipt-id"))
    elif command == "MESSAGE":
        print("MESSAGE", headers.get("destination"))
        print("  error.class:", headers.get("error.class"))
        print("  body:", body)
        break
    else:
        print(command, headers, body)
        break
sock.sendall(frame("DISCONNECT", {}))
sock.close()
