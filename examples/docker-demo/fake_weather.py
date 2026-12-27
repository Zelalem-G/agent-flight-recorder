"""A fake of the two Open-Meteo APIs that the demo agent calls. Same answer every time."""

import json
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from urllib.parse import parse_qs, urlsplit


class Handler(BaseHTTPRequestHandler):
    def do_GET(self):
        url = urlsplit(self.path)
        if url.path == "/v1/search":
            name = parse_qs(url.query).get("name", [""])[0]
            self.reply(200, {"results": [{"name": name, "latitude": 11.59, "longitude": 37.39}]})
        elif url.path == "/v1/forecast":
            self.reply(200, {"current": {"temperature_2m": 26.9, "relative_humidity_2m": 31, "wind_speed_10m": 16.9}})
        else:
            self.reply(404, {"error": "not found"})

    def reply(self, status, document):
        body = json.dumps(document).encode()
        self.send_response(status)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)


if __name__ == "__main__":
    ThreadingHTTPServer(("0.0.0.0", 9091), Handler).serve_forever()
