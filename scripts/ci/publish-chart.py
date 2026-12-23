#!/usr/bin/env python3
import base64
import os
import sys
import urllib.error
import urllib.request
from pathlib import Path

url = os.environ['CHARTMUSEUM_INTERNAL_URL'].rstrip('/')
username = os.environ['CHARTMUSEUM_INTERNAL_USERNAME']
password = os.environ['CHARTMUSEUM_INTERNAL_PASSWORD']
if not url.startswith('https://') or not username or not password:
    raise SystemExit('Configure the ChartMuseum HTTPS URL and publisher credentials.')
charts = list(Path(sys.argv[1] if len(sys.argv) > 1 else 'delivery').glob('remote-cache-*.tgz'))
if len(charts) != 1:
    raise SystemExit('Expected exactly one packaged chart.')
credentials = base64.b64encode(f'{username}:{password}'.encode()).decode()
request = urllib.request.Request(
    url + '/api/charts', data=charts[0].read_bytes(), method='POST',
    headers={'Authorization': 'Basic ' + credentials, 'Content-Type': 'application/gzip'},
)
try:
    with urllib.request.urlopen(request, timeout=60) as response:
        print(f'Published {charts[0].name}: HTTP {response.status}')
except urllib.error.HTTPError as error:
    if error.code == 409:
        raise SystemExit(f'{charts[0].name} is already published; chart versions are immutable, release a new tag.')
    raise
