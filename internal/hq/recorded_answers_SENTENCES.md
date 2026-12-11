# HQ's recorded answers

- RA-DECODE — Every answer HQ's own T1 recorded for a Mate (its change routes, the change standings, the stage tier read; `hqtest/recordings`, copied at the mate-hq commit `.mate-hq-ref` pins) decodes into the type zcp reads it with, every field HQ sends named by that type or declared unread here. Breaks: HQ renames a field zcp reads, or zcp reads one under a name HQ does not send, and zcp reads the answer as if the field were absent.
