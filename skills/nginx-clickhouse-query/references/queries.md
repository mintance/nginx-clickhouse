# Example queries

These use the recommended schema and the `metrics.nginx` table. Adjust the names and time ranges as needed.

## 5xx error rate, 5-minute buckets, last hour

```sql
SELECT
    toStartOfFiveMinutes(TimeLocal) AS t,
    count() AS requests,
    countIf(Status >= 500) AS errors,
    round(100 * errors / requests, 2) AS error_pct
FROM metrics.nginx
WHERE Date >= today() - 1 AND TimeLocal >= now() - INTERVAL 1 HOUR
GROUP BY t
ORDER BY t;
```

## Endpoints with the most 5xx, last 24 hours

```sql
SELECT
    splitByChar('?', splitByChar(' ', Request)[2])[1] AS path,
    count() AS errors,
    groupUniqArray(5)(Status) AS statuses
FROM metrics.nginx
WHERE Status >= 500 AND Date >= today() - 1 AND TimeLocal >= now() - INTERVAL 1 DAY
GROUP BY path
ORDER BY errors DESC
LIMIT 10;
```

## Slowest endpoints by p95, ignoring rarely-hit paths

```sql
SELECT
    splitByChar('?', splitByChar(' ', Request)[2])[1] AS path,
    count() AS requests,
    round(quantile(0.5)(RequestTime), 3) AS p50,
    round(quantile(0.95)(RequestTime), 3) AS p95,
    round(quantile(0.99)(RequestTime), 3) AS p99
FROM metrics.nginx
WHERE Date >= today() - 1 AND TimeLocal >= now() - INTERVAL 1 DAY
GROUP BY path
HAVING requests >= 100
ORDER BY p95 DESC
LIMIT 10;
```

## Bot vs. human traffic share

```sql
SELECT
    if(IsBot = 1, BotClass, 'human') AS class,
    count() AS requests,
    round(100 * count() / sum(count()) OVER (), 2) AS pct
FROM metrics.nginx
WHERE Date >= today() - 7
GROUP BY class
ORDER BY requests DESC;
```

## AI crawlers and how much they download

```sql
SELECT
    BotName,
    count() AS requests,
    formatReadableSize(sum(BytesSent)) AS downloaded
FROM metrics.nginx
WHERE BotClass = 'ai' AND Date >= today() - 7
GROUP BY BotName
ORDER BY requests DESC;
```

## Top external referrers (humans only)

Replace `example.com` with the site's own domains, or internal links will fill the list.

```sql
SELECT RefererDomain, count() AS requests
FROM metrics.nginx
WHERE RefererDomain NOT IN ('', 'example.com', 'www.example.com') AND IsBot = 0 AND Date >= today() - 7
GROUP BY RefererDomain
ORDER BY requests DESC
LIMIT 20;
```

## Is one host misbehaving?

```sql
SELECT
    Hostname,
    count() AS requests,
    round(100 * countIf(Status >= 500) / requests, 2) AS error_pct,
    round(quantile(0.95)(RequestTime), 3) AS p95
FROM metrics.nginx
WHERE Date >= today() - 1 AND TimeLocal >= now() - INTERVAL 1 HOUR
GROUP BY Hostname
ORDER BY error_pct DESC;
```

## Bandwidth by file type

```sql
SELECT
    if(UrlExtension = '', '(none)', UrlExtension) AS ext,
    count() AS requests,
    formatReadableSize(sum(BytesSent)) AS bytes
FROM metrics.nginx
WHERE Date >= today() - 1
GROUP BY ext
ORDER BY sum(BytesSent) DESC
LIMIT 15;
```

## Device and browser mix (humans only)

```sql
SELECT DeviceType, Browser, count() AS requests
FROM metrics.nginx
WHERE IsBot = 0 AND Date >= today() - 7
GROUP BY DeviceType, Browser
ORDER BY requests DESC
LIMIT 20;
```

## Most recent slow requests

```sql
SELECT TimeLocal, Hostname, Status, RequestTime, Request
FROM metrics.nginx
WHERE RequestTime > 1 AND Date >= today() - 1 AND TimeLocal >= now() - INTERVAL 1 HOUR
ORDER BY TimeLocal DESC
LIMIT 20;
```
