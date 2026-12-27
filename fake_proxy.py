"""Имитатор доверенного прокси: слушает :9090, перенаправляет запросы
на сервис :8080 с адреса 127.0.0.2 и задаёт X-Real-IP клиента."""
import http.client
import http.server


class Proxy(http.server.BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.1"

    def proxy(self):
        body = (self.rfile.read(int(self.headers["Content-Length"]))
                if self.headers.get("Content-Length") else None)
        try:
            conn = http.client.HTTPConnection(
                "127.0.0.1", 8080, source_address=("127.0.0.2", 0))
            conn.request(self.command, self.path, body, headers={
                "X-Real-IP": self.client_address[0],
                "Cookie": self.headers.get("Cookie", "")})
            resp = conn.getresponse()
            data = resp.read()
        except OSError:
            self.send_error(502)
            return
        self.send_response(resp.status)
        if ct := resp.getheader("Content-Type"):
            self.send_header("Content-Type", ct)
        self.send_header("Content-Length", str(len(data)))
        self.end_headers()
        self.wfile.write(data)

    do_GET = do_POST = do_PUT = do_DELETE = proxy

    def log_message(self, *args):  # без журнала обращений в stderr
        pass


http.server.ThreadingHTTPServer(("", 9090), Proxy).serve_forever()
