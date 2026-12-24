"""Download a sample of 2015 NYC yellow-taxi trips *with coordinates*.

TLC's parquet files only carry zone IDs, even for 2015, and the old S3 CSVs
are no longer public. The NYC Open Data copy of the 2015 dataset (2yzn-sicd)
still has pickup/dropoff lat/lon, but it times out on large or filtered
queries. So this asks for the first 1,000 trips of every hour, which uses the
time index and returns in seconds.

The sample is uniform over hours and days (what the time features need), and
biased towards the first few minutes of each hour (about 15-20k trips start
per busy hour), which does not affect the features.

Each hour is cached on disk, so an interrupted run resumes where it stopped.

Usage: python download_2015.py <out_dir> 2015-01 2015-02 2015-03
"""

import calendar
import csv
import io
import os
import sys
import time
import urllib.parse
import urllib.request
from concurrent.futures import ThreadPoolExecutor
from pathlib import Path

URL = "https://data.cityofnewyork.us/resource/2yzn-sicd.csv"
COLUMNS = "pickup_datetime,dropoff_datetime,pickup_latitude,pickup_longitude,dropoff_latitude,dropoff_longitude"
PER_HOUR = 1000


def fetch_hour(cache: Path, day: str, hour: int) -> bool:
    path = cache / f"{day}T{hour:02d}.csv"
    if path.exists():
        return True
    start, end = f"{day}T{hour:02d}:00:00", f"{day}T{hour:02d}:59:59"
    query = {
        "$select": COLUMNS,
        "$where": f"pickup_datetime between '{start}' and '{end}'",
        "$order": "pickup_datetime",
        "$limit": str(PER_HOUR),
    }
    url = URL + "?" + urllib.parse.urlencode(query)
    for attempt in range(15):
        try:
            with urllib.request.urlopen(url, timeout=90) as r:
                body = r.read().decode()
            rows = list(csv.reader(io.StringIO(body)))
            tmp = path.with_suffix(".tmp")
            with open(tmp, "w", newline="") as f:
                csv.writer(f).writerows(rows[1:])
            tmp.rename(path)
            return True
        except Exception:  # 503s and timeouts are common; back off and retry
            time.sleep(min(15, 2 ** attempt))
    print(f"gave up on {start}; re-run to resume", flush=True)
    return False


def main(out_dir: str, months: list[str]):
    out = Path(out_dir)
    cache = out / "cache"
    cache.mkdir(parents=True, exist_ok=True)
    for month in months:
        path = out / f"{month}.csv"
        if path.exists():
            print(f"{path} exists, skipping")
            continue
        year, mon = map(int, month.split("-"))
        days = [f"{month}-{d:02d}" for d in range(1, calendar.monthrange(year, mon)[1] + 1)]
        jobs = [(d, h) for d in days for h in range(24)]
        t0 = time.time()
        with ThreadPoolExecutor(max_workers=int(os.environ.get("WORKERS", "12"))) as pool:
            ok = list(pool.map(lambda j: fetch_hour(cache, *j), jobs))
        if not all(ok):
            print(f"{month}: {ok.count(False)} hours missing; not assembling", flush=True)
            continue
        n = 0
        with open(path, "w", newline="") as f:
            w = csv.writer(f)
            w.writerow(COLUMNS.split(","))
            for d, h in jobs:
                with open(cache / f"{d}T{h:02d}.csv", newline="") as part:
                    rows = list(csv.reader(part))
                w.writerows(rows)
                n += len(rows)
        print(f"{month}: {n:,} trips in {time.time() - t0:.0f}s -> {path}", flush=True)


if __name__ == "__main__":
    main(sys.argv[1], sys.argv[2:])
