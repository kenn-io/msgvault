import importlib.util
from http.server import BaseHTTPRequestHandler, HTTPServer
from pathlib import Path
import threading
import unittest


spec = importlib.util.spec_from_file_location("benchmark", Path(__file__).with_name("benchmark-first-start-upgrade.py"))
benchmark = importlib.util.module_from_spec(spec)
spec.loader.exec_module(benchmark)


class UpgradeHandler(BaseHTTPRequestHandler):
    def do_GET(self):
        self.send_response(200)
        if self.path != "/complete":
            self.send_header("X-Msgvault-Archive-Upgrade", self.path[1:])
        self.end_headers()
        self.wfile.write(b"{}")

    def log_message(self, format, *args):
        pass


class UpgradeHeaderTest(unittest.TestCase):
    def test_health_allows_completed_upgrade_unless_pending_is_required(self):
        benchmark.check_health_upgrade(None, False)
        benchmark.check_health_upgrade("pending", False)
        benchmark.check_health_upgrade("pending", True)
        with self.assertRaises(RuntimeError):
            benchmark.check_health_upgrade(None, True)

    def test_freshness_requires_the_expected_header(self):
        server = HTTPServer(("127.0.0.1", 0), UpgradeHandler)
        thread = threading.Thread(target=server.serve_forever)
        thread.start()
        try:
            url = f"http://127.0.0.1:{server.server_port}"
            for path, expected in (("/pending", "pending"), ("/complete", None)):
                with self.subTest(path=path):
                    _, response = benchmark.request(url, path)
                    self.assertEqual(expected, response["upgrade"])
                    results = {name: response for name in ("explore", "list", "email", "chat")}
                    benchmark.check_freshness(results, path == "/pending")
                    with self.assertRaises(RuntimeError):
                        benchmark.check_freshness(results, path != "/pending")
        finally:
            server.shutdown()
            thread.join()
            server.server_close()


if __name__ == "__main__":
    unittest.main()
