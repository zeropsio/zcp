# Chief reads

- CR-NEWFIELD — If HQ adds fields to an envelope, project, service or port, the Chief still reads the known fields. Breaks: an HQ update hides projects or services from the Chief.
- CR-LISTS — The Chief accepts empty lists and rejects malformed or incomplete answers. Breaks: a missing list, id or ports makes an incomplete inventory look complete.
- CR-FILTER — If the Chief asks for one project's services, it receives only that project's services. Breaks: the Chief reports another project's services.
- CR-REFUSAL — If HQ refuses a Chief read with `not_chief`, the caller receives a permission error with HQ's reason. Breaks: the caller loses the reason that access failed.
