---
search: mate
description: Sizing production - what to ask the person, measuring the app's memory under load, setting limits that cap the monthly price without restarting the app, and what to do when an app ran out of memory.
---

# How big production should be

Read this before you tell the person how to put the app live, and when a running app restarted or got slow.

A maximum is a ceiling for the bill, not a purchase: Zerops gives a service more CPU and RAM when it's busy and takes them back later. Without limits of yours, production gets the defaults of the platform, and the highest possible bill scares people. Don't count on a disk getting smaller again.

## 1. Ask about the business, not about traffic

Ask once, in the person's words: how many orders, bookings or sign-ups they expect on the busiest day, and whether something will bring many people at once: an ad, a newsletter, a mention by someone with a large audience.

Customers are not visitors. When the person doesn't know their visitors, count 100 for each order and 50 for each sign-up. In the busiest hour, people then open about `visitors per day / 3600` pages a second. For 10 orders a day, that's about one page every 4 seconds.

For something that brings many people at once:

| What | Count with |
|---|---|
| An ad on the web or on social media, a newsletter | 10 times the normal busiest hour |
| A link on a popular site, such as Reddit or Hacker News | 10 new visitors a second and 600 at the same time, however small the app is |
| TV, a large live stream, a well-known person | Thousands within a minute. Ask how many people will watch. |

The last two don't grow from the app's normal traffic, so a multiple of it says nothing. Scaling can't follow them either, so production needs more containers and RAM before the event. Load the app with that number of visitors in the Draft, then tell the person the date, the minimum containers and the minimum RAM to set on production's service in Zerops, what they cost, and the old values to set back afterwards. Keep this out of production's setup: it's temporary, and a release leaves it alone.

A page is many requests. Open it in the browser and count those that reach the app: the HTML, its own scripts, styles, fonts and pictures, and every call the page makes after it loads, also while it stays open. Files from a CDN or Object Storage don't count, the API calls do. Multiply the pages by that number.

## 2. Find the heaviest action

For a small app, the size depends on the heaviest thing one person can do, not on the visitors: an upload kept in memory, resizing a picture, a PDF, an import, a report over all records. Find these in the code, background workers included.

Make the action lighter before you make the service bigger: stream an upload to Object Storage, limit how many jobs run at once, read a large table in pages.

## 3. Measure it in the Draft

Run the app with the `start` command of its production setup, in the leased container and on a free port. The dev server needs more memory. Keep test data apart from the person's, send no real e-mails, texts or payments, and delete everything afterwards.

1. Open a few pages with all their requests, then read the memory: `grep -E 'VmRSS|VmHWM' /proc/<pid>/status`. `VmRSS` is the use now and `VmHWM` the highest so far. Add up all processes of the app.
2. Run the heaviest action 5 times at once with the largest input the app accepts, together with normal page views, and read `VmHWM` again. Then 10 times. Send large files with `curl`, which reads them from disk.
3. The **jump** is the difference between the peak and the use before it. Add what went to swap: `cat /sys/fs/cgroup/memory.swap.current`. Swap hides a jump that was too big for the RAM.
4. Divide the jump by the number of actions. That's what one more of them costs.

## 4. Set the limits

| Setting | Value |
|---|---|
| `minFreeRamGB` | The jump. Zerops adds RAM within about 10 seconds, in steps that grow as long as the app needs more. Until then, the app has only the RAM that is already free. |
| `maxRam` of a runtime | At least twice the peak. |
| `maxRam` of PostgreSQL | 4, 8, 16 or 24 GB. Its memory settings grow at these sizes, and only then it restarts, which is a short outage for a single database. RAM between two sizes only caches more data. |
| `maxDisk` | 10 GB for a runtime that keeps no files. For a database, three times the data you expect in two years, at least 20 GB. |
| `maxCpu` | As many cores as the app can use at once: 2 for a process that computes in one thread, such as Node.js, and one for each parallel job otherwise. Too few only make it slower. |
| `maxContainers` | This caps the price. 2 or 3 for a small web app, never 1 to save money. A part whose line in zerops.yaml says `# containers: one` keeps 1. |

When you aren't sure, choose the larger RAM and fewer containers. A high maximum costs nothing until the app uses it, too little RAM restarts the app. A database that fills its disk stops.

Set them with `zerops_scale` on the stage service or the database of this project, then carry them over with `zerops_workflow action="group-recipe" scaling="<hostname>"`.

Leave `minContainers` and the highly available variants in production's setup as they are. The line above a part's setup in zerops.yaml says whether it can run in several containers. The person chooses only whether to pay for spare copies when they put the app live.

Production for real customers runs every runtime in at least two containers, except a part whose line says one. So make work safe that must happen only once. Put a job on a schedule into `run.crontab` with `allContainers: false`, which runs it in one container. Let a program that must run all the time but only once, such as a chat bot, take a lock in the database first: the second container waits and takes over when the first one fails.

## 5. Tell the person the price

Work out both ends from `zerops_knowledge uri="zerops://docs/billing/pricing"`: the price at the minimums, and the ceiling with every service at its maximum in every container. Add the project core and the storage. Say it in two or three sentences, as an estimate:

> It should cost about $8 a month, and at most about $36. The $36 is a safety limit, not what you'll pay: Zerops uses more when you're busy and less when you're not. If your shop outgrows it, I can raise it.

Name the extras only when the app has them, such as a lot of traffic or many stored files.

## 6. When the app was down or slow

Nobody is told when a service reaches its limit, so look for it yourself:

- **It restarted or was down:** read production's log with `zerops_observe action="logs"` and look for `OOM Alert: Process '...' terminated`. If it's there, the app ran out of memory. The next entry, with the same time, says why: `granted 0.50GB, max: 2.00GB, minFree: 0.06GB`. A search for `OOM Alert` returns only the first entry, so read the log around that time.
  - `granted` is close to `max`: the app reached its limit. Raise `maxRam`.
  - `granted` is well below `max`: the jump was faster than the scaling. Raise `minFreeRamGB`.
  - It happens again and again, and the use only grows: look for a memory leak before you raise anything.
- **It's slow:** the CPU may be at its maximum. Measure again, then raise `maxCpu` or `maxContainers`.

A new limit reaches production with the next release. Tell the person the new highest price with it.

After the first release, offer to read the log again after their first busy days.
