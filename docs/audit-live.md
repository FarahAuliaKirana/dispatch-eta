# Audit of the running service

Output of [`tools/audit_log.py`](../tools/audit_log.py) on the log of the
matching service after a load test. The rigged copy gives every driver whose
number leaves 7 when divided by 20 a secret 15 s head start, in single matches
and in batches, and logs the true pickup times. Load: `dispatch.js` for 1 minute,
and `realistic.js` with the `long-batch` settings from the README.

## As it is, 100 rides/s

```
6,001 rides (0 from batches), 2,000 drivers; 6,001 rides had somebody to compare with
rule       OK: 0 rides went to a slower driver than one passed over
distances  OK: 0 drivers won more often than their distance explains
excuses    OK: 0 of 0 drivers marked as taken have no other ride to show for it
```

## Rigged, 100 rides/s

```
6,001 rides (0 from batches), 2,000 drivers; 6,001 rides had somebody to compare with
rule       BROKEN: 301 rides went to a slower driver than one passed over, by driver:
             d547: 7
             d747: 7
             d1267: 7
             d127: 7
             d287: 7
             d887: 6
             d307: 6
             d907: 6
             d1747: 5
             d407: 5
             e.g. ride d6e3e8e81a952203: d507 at 24 s instead of d1022 at 12 s
             e.g. ride a09ecca9b73edf2b: d1067 at 32 s instead of d965 at 30 s
             e.g. ride 18d73f12caa83ed6: d1667 at 37 s instead of d1089 at 35 s
distances  CHECK: 44 drivers won more often than their distance explains
             d547: 12 rides, 4.3 expected
             d1267: 11 rides, 4.4 expected
             d127: 10 rides, 3.8 expected
             d307: 8 rides, 1.9 expected
             d907: 9 rides, 3.0 expected
             d747: 11 rides, 5.3 expected
             d887: 9 rides, 3.4 expected
             d287: 9 rides, 3.4 expected
             d1227: 9 rides, 3.4 expected
             d707: 10 rides, 4.5 expected
excuses    OK: 0 of 0 drivers marked as taken have no other ride to show for it
```

## As it is, rush with batches

```
1,934 rides (664 from batches), 1,200 drivers; 1,270 rides had somebody to compare with
rule       OK: 0 rides went to a slower driver than one passed over
distances  OK: 0 drivers won more often than their distance explains
excuses    OK: 0 of 0 drivers marked as taken have no other ride to show for it
```

## Rigged, rush with batches

```
1,953 rides (696 from batches), 1,200 drivers; 1,257 rides had somebody to compare with
rule       BROKEN: 31 rides went to a slower driver than one passed over, by driver:
             r1047: 1
             r1127: 1
             r667: 1
             r1147: 1
             r967: 1
             r327: 1
             r527: 1
             r1207: 1
             r1187: 1
             r907: 1
             e.g. ride 1e074da54ba0a944: r1047 at 27 s instead of r124 at 25 s
             e.g. ride aa9836d26a6eeb7f: r1127 at 71 s instead of r191 at 57 s
             e.g. ride 4df3d00cf11d0109: r667 at 53 s instead of r244 at 44 s
distances  OK: 0 drivers won more often than their distance explains
excuses    OK: 0 of 1 drivers marked as taken have no other ride to show for it
```
