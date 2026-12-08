# The Mate's state read

- MS-READ — The Mate's state read asks HQ (`GET /api/mate/state` under the project key) and answers facts only from HQ's answer; a refusal (HQ's 404 for a project with no Mate included), an answer naming another project and an answer without a Mate object are unread with their cause. Breaks: another project's or no Mate's state reads as this Mate's, or an unread state reads as no application, no Chief, no change or unrestricted merging.
- MS-DOWN — HQ not answering the read is "HQ unavailable" (an UnavailableError behind the read's error) with every fact unknown, never an earlier state. Breaks: a tool reports or acts on facts HQ did not give now, or reads HQ's outage as HQ's refusal.
- MS-PART — An unread section or change entry leaves the other parts readable. A query the unread part could answer stays unknown. Breaks: one field of a change darkens every reader's state, or an unread change becomes an absent change.
