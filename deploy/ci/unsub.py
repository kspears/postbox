# Stands in for a sender's one-click unsubscribe endpoint (mail-mcp criterion 24): HTTPS on
# 443 as unsub.example.test, answering every POST with 200 and printing it for test.sh.
# http.server's own handler refuses POST, hence this one.
import http.server
import ssl


class Handler(http.server.BaseHTTPRequestHandler):
    def do_POST(self):
        body = self.rfile.read(int(self.headers.get("Content-Length", 0))).decode()
        print(f"POST {self.path} {self.headers.get('Content-Type')} {body}", flush=True)
        self.send_response(200)
        self.end_headers()

    def log_message(self, *args):
        pass


server = http.server.HTTPServer(("", 443), Handler)
tls = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
tls.load_cert_chain("/keys/tls/tls.crt", "/keys/tls/tls.key")
server.socket = tls.wrap_socket(server.socket, server_side=True)
server.serve_forever()
