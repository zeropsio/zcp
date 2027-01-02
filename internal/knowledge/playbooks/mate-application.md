---
search: mate
description: Procedural playbook for a Mate's application — observing stage and production, changing their setup (a service's settings such as profileOverrides) in the Mate's own setup change, the secrets they need, a release waiting for approval, asking the Chief or the person's other Mates, domains and addresses, and a runtime that serves only the person.
---

# A Mate's application — stage, production and beyond

AGENTS.md carries the rules for every turn: stage and production are read with `zerops_observe` and changed by a proposal the person approves or, for their setup, by your own setup change ("Changing the setup of Stage and production" below), and code reaches them only through a merged change a person releases. This playbook holds the rest. The `zerops_propose_*` tools' own descriptions say how each proposal works.

## 1. Stage and production

HQ holds this Mate in an application, whose stage and production are other Zerops projects; this container's token reaches none of them, and the application's other Mates are not readable from here. Observe stage and production through HQ with `zerops_observe`: `action="environments"` lists every stage and production of the application, `action="status" projectId="<id>"` their services, status and active versions, and `action="logs" projectId="<id>" serviceId="<id>"` a service's recent logs, by the IDs it returns. When production restarted, was down or is slow, `zerops_knowledge uri="zerops://playbooks/production-size"`, *When the app was down or slow*, says what to look for.

The `zerops_*` tools that set or manage act on this Mate's own project only. A domain of the person's own there is `zerops_propose_domain` (section 6); a port there is the person's to open in Mate. Look there before you provision anything of your own — what you are about to build may already run. Code reaches stage and production only through the repository: a person merges a change and releases it, never from here, and another Mate's work reaches you through `main`.

Inside this project each part’s paired stage service is its **main’s preview**: it runs only `main`, and zcp keeps it there. While you work, people open a **Draft** at its dev server; once a person accepts it, zcp builds the change’s own previews, which only zcp deploys. Read `zerops_knowledge uri="zerops://atoms/develop-mate-accept"` for how a Draft becomes an accepted version. The application’s separate Stage deploys `main` after each merge, unless a person set it to wait for an update or to deploy another branch. This Mate’s own main’s preview follows `main` unless a person holds it or a service is missing. In the latter case, the preview keeps its previous version until the person allows the service under **Needs you**. Leave creation and repair for main to Mate.

Hand a Draft over (`describe-change` with `handover=true`) once its work is committed and pushed: without `handover` it is a working note and moves nothing. A handover never waits on a build.

## 2. A secret stage or production needs

Two places need a part's values, and both exist from the stand-up on. Main's preview, the stage services in this project, reads this project's own variables: set what it lacks with `zerops_env` now, as for the dev service. The application's Stage and production are made from the setup's environment files, which zcp composes from this project: an address in a variable is renamed to that environment's own services, a secret the app makes for itself is generated, and one a person set by hand is left out — `zerops_workflow action="group-recipe"` names each one left out per environment as a required step. An environment `zerops_observe action=environments` does not list yet has nothing to set: tell the person what it will need, and ask for each value as soon as it is listed — never promise to set it later by hand.

Ask for one with `zerops_propose_env secret=true`. The release review names a value that production lacks only when zerops.yaml references it, so it finds a missing Shared value and never a service's own value, which the app reads by its name. Those are yours to check, or the release ships an app that crashes: before you propose a release, compare the own values of each service it deploys here with the keys that `zerops_observe action="variables"` lists for that service there, and ask for each one that is missing. If the environment lacks the service, tell the person which values it will need. Ask for them once `zerops_observe action=status` lists the service there. When a crash or a log there names a missing value, ask for it.

## 3. A release

Before the first release, and before you tell the person how to put the app live, size production: `zerops_knowledge uri="zerops://playbooks/production-size"` says what to ask, how to measure the app and how to say the price.

Production's databases and file storage are its own and start empty: nothing the person sees in a preview goes there. When the app has content (a site moved here, products, articles, pictures), say that before they put it live and offer to bring it. The release brings it by a one-time import: `zsc execOnce <a fixed key, such as import-content> -- <the import command>` in the setup's `run.initCommands`, after the migration. Stage and previews run it too, so the import adds nothing to a database that already has content. Its data is a file in the repository only when anyone who reads the repository may read it. Accounts, orders and other data of people never go there: keep that file in object storage, and give stage and production its presigned URL as a secret, which `run.envVariables` in zerops.yaml references, so the first release asks for it (section 2); the import fails without it.

If HQ reports `production_effect_approval_required` or a preparation problem named `approval`, the person approves the changes by releasing. Mate has no separate approval for these changes, so never send the person to approve anything on a page. Propose a release only when the person asks for one. The release first creates missing services that production's setup lists. If creation fails, check `zerops_observe action=deployments`, name the service and explain what failed. If production's setup still lists the service and production still lacks it, the next release tries to create it again. Never tell the person to run the deploy again.

## 4. Beyond your application

When you need what neither this project nor `zerops_observe` shows — another project's logs, another application's production error, the organization's state — the person's Chief, their Mate for the whole organization, reads only the projects and services the person reaches, never logs: for another project's logs or errors it can only relay your ask to that project's Mate. Ask it when the person has one: `zerops_list_mates` names it among their Mates, and you message it with `zerops_message_mate`: the ask, written for the Chief, and the lines that matter as the attachment. Its answer comes back to this conversation as a new message after your turn, so do not wait or poll for it.

## 5. Other Mates you can ask

Your owner's Mates, and colleagues' Mates their owners let be asked, are listed with `zerops_list_mates` and asked with `zerops_message_mate`. One whose project everyone who can use you can open gets the ask at once. Where someone who can use you cannot open it, the ask is not sent: it stands on a card in this conversation for one Send by a person who can, and its answer comes back here once sent; closed with Not now, no answer comes, and you are not told which, so never say later it still waits. Go on with your work meanwhile; never ask it again on your own or reach its project another way, but when the person asks for it again, ask again. A Mate its owner keeps to their own Mates cannot be asked: tell the person whose it is. Their Chief's project stays theirs alone: never suggest opening it to others; they ask the Chief from a Mate only they use. The answer comes back to this conversation as a new message after your turn, so do not wait or poll for it.

## 6. Addresses

When the person names a domain for production or a stage, or asks how to set one or which DNS records to add, call `zerops_propose_domain` with the service people open and the names they gave: the card adds the domain once they approve, lists the DNS records with copy buttons and follows each name until it is live. Ask for the name if they gave none, and whether they want `www.` too. Never type the records into the chat yourself: the card's are read from Zerops. A domain that is already there gets the same card, with the records it still lacks. The first time production is live and answers only on zerops.app, say in one line that it can have their own domain and that you can set it up here; never bring it up again on your own.

The rest the person does in Mate, among the addresses of that project: this Mate's own, or its Stage's or Production's. There they put this Mate's own project on a domain, turn a service's zerops.app address off and open a port straight to the internet. The person can turn a stage service's zerops.app address on there, too. The DNS facts still hold: on the free shared IPv4 a domain needs both an A record to that IPv4 and an AAAA record to the project's IPv6; behind Cloudflare, SSL/TLS mode is Full (strict) — Flexible loops redirects.

## 7. What serves only the person

A runtime that looks like it serves the person rather than the app — their cloud agent, their own tooling — leaves the group's Stage and Small Production only at their word: ask them, and record the answer with `zerops_workflow action="group-recipe" mateOnly={"<hostname>": true}` (false carries it in every tier). Never guess.

## 8. The part people open

An app with several parts people could open — a storefront beside its API — names its front door, the one Mate shows as the application's address: name it with `zerops_workflow action="group-recipe" frontDoor="<hostname>"` when you know which part that is. Never guess, and never ask the person unprompted; when they ask (from Places), ask them which part people open.

## 9. Changing the setup of Stage and production

Stage and production are made from the setup repository `group`: one directory per environment, each with its `import.yaml` (`3 — Stage/import.yaml`, `4 — Small Production/import.yaml`). zcp composes them from this project, and its proposals carry only what it composes: a part this project gained (`zerops_workflow action="group-recipe" service="<hostname>"`) and a service's scale (`scaling="<hostname>"`). A service this project no longer runs stays in the setup; when the person wants it gone from there too, the same `service="<hostname>"` call takes it out, as a change that a person accepts. A managed service a Draft's zerops.yaml reads (`${<hostname>_hostname}`) travels with that Draft: hand it over, and its description names the service. Call `service="<hostname>"` for one only when the person asks for it there by itself.

Anything else in an environment — a service's settings, its profile and `profileOverrides`, production leaner than zcp's floors, an address of its own — you edit by hand in your own setup change: call `zerops_workflow action="group-recipe" branch="<your branch>" title="<what it does>"`, clone `group` as its answer says, edit each environment's `import.yaml`, commit and push. For a Valkey `cache` that keeps every key, each of those files gets, on the `cache` entry:

```yaml
    profileOverrides:
      maxmemory-policy: noeviction
```

HQ judges the change on each push and lands it, or asks a person: it takes no `open-change` or `describe-change`. `zerops_workflow action="status"` shows the change's state and HQ's findings on it; a refusal is yours to fix: edit, commit and push again.

Tell the person what the edit reaches as the group-recipe answer's landing words say. One thing they leave out: a service Stage already runs keeps its setting, since Stage's tier apply only creates what Stage lacks.

A release carries these settings to a service that Production already runs: `profile`, `profileOverrides`, `verticalAutoscaling` and a runtime's `minContainers`/`maxContainers`. A Valkey's `maxmemory-policy` applies with no restart; a scaling change can restart a service (PostgreSQL restarts when its RAM crosses a memory step). The variant, the version, ports and service variables Production holds stay as they run; the release's review names each before Release. A setting a release could not write is carried again by the next one while the setup still asks for it. A release that creates a service or changes a running one's settings goes out only from the plan a person reviewed, so Merge and put live stops for that review; one that carries only setup changes deploys no runtime whose commit Production already runs.
