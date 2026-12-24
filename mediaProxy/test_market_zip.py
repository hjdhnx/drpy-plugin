import os
import shutil
import subprocess
import sys
import tempfile
import unittest
from pathlib import Path

HERE = Path(__file__).resolve().parent


class MarketZipTest(unittest.TestCase):
    def test_android_rejects_legacy_linux_binary(self):
        # The former market build ran on Android but could not use system DNS.
        with tempfile.TemporaryDirectory() as tmp:
            work = Path(tmp)
            source = work / 'main.go'
            source.write_text('package main\nfunc main() {}\n', encoding='utf-8')
            binary = work / 'legacy'
            subprocess.run(
                ['go', 'build', '-o', str(binary), str(source)],
                env={**os.environ, 'GOOS': 'linux', 'GOARCH': 'arm64', 'CGO_ENABLED': '0'},
                check=True,
            )
            packager = work / 'market_zip.py'
            shutil.copyfile(HERE / packager.name, packager)
            result = subprocess.run(
                [sys.executable, '-I', str(packager), '--ver', '0.0.0',
                 '--platform', 'android', '--android', str(binary)],
                capture_output=True, check=False,
            )
            self.assertNotEqual(result.returncode, 0)
            self.assertIn(b'GOOS=android GOARCH=arm64 CGO_ENABLED=1', result.stderr)
            self.assertFalse((work / 'dist').exists())


if __name__ == '__main__':
    unittest.main()
