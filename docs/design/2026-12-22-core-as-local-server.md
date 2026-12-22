# DHIS2 core as the local server, instead of the hub

A study written 22 December 2026, after colleagues asked whether the maintenance and support burden of the facility hub would be better spent on DHIS2 core itself: make core easy enough to install at a facility, and make it synchronise metadata and data with central. Nothing here changes the hub.

**How it was done.** Two DHIS2 2.43.3 servers, one as central and one as the facility, on a test machine with synthetic data, and the Laos HMIS demo for national-size metadata. Core's source was read at 2.40, 2.42, 2.43 and master. "Tested" below means run on those two servers. What is said about the hub comes from its own documents and tests, which were not run again.

## In short

**The concern about the hub is right. Core as the local server is not the way out of it, for the facilities the hub is meant for.**

- **Running core locally is closer than expected.** It starts in under a minute, and from 2.44 it can run without a separate Tomcat. Judging by the memory it used, it needs a PC with 8 GB, not a small board.
- **Synchronisation is the problem, and it is not a matter of polish.** Core's sync is a one-way push from a server that owns its data, through one shared account. It loses the author, brings nothing back from central, and does not cope with metadata that changes while the facility is offline. In the tests it also lost data while reporting success.
- **Closing those gaps means building most of the hub's sync again, inside core.** What core would save is the hub's own copy of DHIS2's rules, about a quarter of its code. The rest (sync, devices, certificates, upgrades, monitoring) is needed either way.
- **The hub's real weakness is ownership.** One person wrote and maintains it. No budget or second maintainer is named, and no facility has used it.

**Recommendation:**

1. Do not replace the hub with a local core for health centres without IT staff.
2. Do not take the hub beyond a pilot until it has two named maintainers and a budget.
3. Put core effort into the few changes that help both, listed under "What to ask of core".
4. Keep local core for a different case: hospitals and other large sites with IT staff, which own their data and report upwards.

If nobody will own the hub, the fallback is Android Capture's own offline mode and better connectivity, not local core. A local core needs more support per facility than the hub, not less.

## Metadata that changes while a facility is offline

Synchronising metadata works when nothing goes wrong: 1.5 seconds for a small configuration, and an edit on central arrives. These are the cases that decide it.

| What happens | Local core (tested on 2.43.3) | Hub (from its documents) |
|---|---|---|
| Central makes a field compulsory. The facility has registered people without it | 21 registrations refused. 20 of them were left on central as people with no enrollment. A complete registration saved earlier never arrived: refused records filled the page the job sends, on every run (page size 20 in the test, 60 by default) | Also refused at the push. Each refused save is kept with its author and shown to staff and central. A manager can fix central and resend the group. Saves that do not depend on a refused one go through |
| Central deletes something | The deletion never reaches the facility. Staff go on using it, and central refuses the values | Gone at the next online login within a day, or at once with "Refresh metadata". Saves already made are refused and reported |
| Someone edits metadata at the facility | Accepted. The local edit stayed after later syncs, and nothing reports the difference | Not possible: the hub holds no metadata of its own |
| Someone creates an object at the facility, and central later uses the same code | That metadata version fails, and so does every later one, until someone deletes the local object by hand. The job still says COMPLETED | Not possible |
| Central's own metadata has a fault | One category combination with duplicate translations, used by 34 of 6,146 data elements, stopped the whole national import | Not affected: answers are stored as central gave them |
| A new user is added on central | The user is copied without a password and cannot log in until a local administrator sets one | Logs in online once, with the central password, then offline |

**Local metadata edits cannot be blocked today.** Core has no setting for it (searched in the source). Taking metadata authorities away from local users helps, but sync brings central's user roles along, and each facility still needs a local superuser to set passwords and run jobs.

## Data synchronisation

| | Local core (tested) | Hub (from its documents) |
|---|---|---|
| Who central records as the author | The sync account, for every person, event and value | The staff member |
| Changes made on central (referrals, corrections, another facility) | Never reach the facility: there is no pull | Pulled every 15 minutes, limited to what each user may see |
| Aggregate values | See below | Sent as the author |
| Same record edited on both sides | The facility's copy overwrites central's silently, including fields the facility did not touch | The same. The hub counts a sample of the cases |
| Generated IDs | Both servers gave out the same number (`SYN-0001`) | Reserved on central in advance |
| Refused records | UIDs in a server log. The job says COMPLETED | Listed for staff and central, with Resend and Discard |

**Aggregate values can be lost without a trace.** When the values to send belong to more than one data set, central refuses the whole batch (E8002). The job then logs "SUCCESS", moves its "last successful" time forward, and does not send them again on a later day unless someone edits them. Two ordinary monthly forms on the same day are enough. Turning on `dataEntryAutoGroup` on central (new in 2.43, off by default) fixed it in the test. The nearest issue found in Jira is DHIS2-19080, which is related but not the same.

These sync jobs are in use, by organisations that push data one way from servers they manage with their own IT staff. That is what they were built for. The tracker jobs were removed in 2.42 and rebuilt in 2.42.4 and 2.43. Ownership transfers are not synchronised yet (DHIS2-21780, planned).

## Running it at a facility

| | Local core 2.43.3 (measured on 4 fast cores, not on a Pi) | Hub (from PERFORMANCE.md) |
|---|---|---|
| Memory | 1.1 GB after start. 2.3 GB while importing national metadata, plus 0.25 GB for PostgreSQL | 130 to 660 MB at peak |
| Start | 17 to 53 s | Not compared |
| National metadata | 66 MB per full version. Import took 57 s, once the faults were repaired and dashboards and visualisations left out. Central needed more than 1.5 GB of heap to create the version, and it took 87 s with 3 GB | Only what staff use |
| Parts to keep running | Java, DHIS2, PostgreSQL with PostGIS. A separate Tomcat until 2.44 | One program |
| DHIS2 upgrades | A database migration at every facility, in step with central: the documentation says not to synchronise metadata between different versions | A hub release that supports both versions, rolled out before central upgrades |
| Data on a stolen disk | Readable, unless the disk is encrypted separately. Includes every synchronised user account | Encrypted. A staff password is needed |
| Installer, service, upgrade with rollback, certificate for the local network, monitoring of all sites | None exists. A tool to install and upgrade is planned (DHIS2-17256) | Built, tested on Raspberry Pis and Windows virtual machines |

There was once a packaged DHIS2 for a single computer, DHIS2 Live. Its last change was in 2019. Easy local installation is something the project has had and let go, so the question "who maintains it?" applies to this option too.

**Where local core is better:**

- Everything works offline, including what the hub refuses: deleting people and events, files, server validation, dashboards and analytics.
- The rules are DHIS2's own. The hub copies some of them, and has to be checked against every new DHIS2 version.
- HISP groups already know how to run it.
- It suits sites that are offline for weeks, or that never share patients with others.
- Facilities have used it for years, mostly for monthly reports. The hub has no field experience.

## What each option costs to maintain

The hub has about 29,700 lines of production Go code, 59,800 lines of tests and test tools, and an app on central of about 10,000 lines.

| Part of the hub | Lines | Would local core remove it? |
|---|---|---|
| DHIS2's rules, copied: tracker, access, aggregate forms | 7,800 | Yes |
| Sync with central | 3,400 | No. Core needs an equivalent |
| Storage, login, encryption, certificates, network, upgrades, recovery | 11,500 | Partly: storage and login. The rest is still needed |
| Wiring and configuration | 7,100 | Partly |

The copied rules are the most expensive quarter. Going by their titles, about 25 of the 62 bugs in [FINDINGS.md](../FINDINGS.md) ("Found by adversarial testing") are the hub answering differently from DHIS2. The others concern sync, power cuts, upgrades, certificates and Windows. A local core would meet those as well.

What core would need to match the hub's sync. The sizes are a judgement, not an estimate by the core team:

| Change | Size |
|---|---|
| Metadata limited to the facility, incremental, with deletions, and able to continue after a fault | Large |
| Pull of the facility's data, with each user's access and without sending it back again | Large |
| Push as the author. Central must then trust a facility's server to act for its users | Large, and a security decision |
| Installer, upgrade with rollback, certificate, encryption, monitoring | Large |
| Login at the facility with the central password | Medium, security-sensitive |
| Refused records kept, shown and resent | Medium |
| A mode where metadata is read-only except for sync | Small to medium |
| Generated IDs reserved per facility | Small to medium |

It would then have to work in every supported version, and core's release cycle is slower than the hub's.

## What to ask of core

These are useful whichever way the decision goes. They repair sync for those who use it now, and they let the hub shrink.

1. **Fix the sync faults found here:** a refused aggregate batch reported as success, refused tracker records blocking the ones behind them, people left without their enrollment, and jobs that say COMPLETED when central refused the data.
2. **One way to ask "what changed since", for metadata and data, with deletions.** The hub now works this out itself, and its hourly check misses deletions.
3. **A version check on save,** so that an edit made offline cannot silently replace a newer one. Android Capture gains as well.
4. **Android Capture trusting a facility server's certificate.** Android is on hold for the hub because of this, and a local core using its own certificate would meet the same obstacle.

## What would change this conclusion

- The core team commits to the large items above, with people and a version number.
- The pilot shows that staff need what the hub cannot do offline, or that sites are offline for weeks.
- The hub finds no second maintainer. Then it should not go further, however well it works.

The hub is also the easier choice to undo. It holds nothing central lacks once its saves are sent, and the apps and the data model stay the same. A local core becomes a second DHIS2 with its own users, metadata and data, and has to be merged back.

## Not tested

- Core on a Raspberry Pi or an ordinary facility PC, and with a smaller heap.
- Core 2.42 and 2.44. The 2.44 packaging was read in the source only.
- The single event sync job, transfers between facilities, and Android against a local core.
- A refused value in a batch when `dataEntryAutoGroup` is on. In the source, one data element that is in no data set still stops the whole batch.
- The hub in the same scenarios, side by side. Its column rests on its own documents.
