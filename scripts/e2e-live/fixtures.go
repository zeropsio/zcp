package main

import (
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
)

func zcpService(minRAM int, mate bool, secrets map[string]string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "  - hostname: zcp\n    type: zcp@1\n    maxContainers: 1\n    verticalAutoscaling: { minRam: %d }\n    vault:\n", minRAM)
	for _, k := range slices.Sorted(maps.Keys(secrets)) {
		fmt.Fprintf(&b, "      %s: { value: %s, sensitive: true }\n", k, strconv.Quote(secrets[k]))
	}
	if mate {
		b.WriteString("      ZCP_VSCODE: \"true\"\n      ZCP_MATE_ENABLED: \"1\"\n" + mateZCP)
	} else {
		b.WriteString(plainZCP)
	}
	return b.String()
}

const (
	mateZCP = `    zeropsYaml:
      zerops:
        - setup: zcp
          run:
            base: zcp@1
            initCommands:
              - curl -sSfL https://zerops.io/zcp/install.sh | sudo sh
              - zcp init
              - sudo -E zcp init nginx
            ports: [ { port: 8080, httpSupport: true } ]
            startCommands:
              - { command: zcp service start nginx, name: nginx }
              - { command: zcp service start vscode, name: vscode }
`
	plainZCP = `    zeropsYaml:
      zerops:
        - setup: zcp
          run:
            base: zcp@1
            initCommands:
              - curl -sSfL https://zerops.io/zcp/install.sh | sudo sh
              - zcp init
            startCommands:
              - { command: sleep infinity, name: idle }
`
	liveServices = `  - hostname: db
    type: postgresql:single@18
    profile: oltp-staging
    priority: 10
  - hostname: fixinit
    type: nodejs@22
    startWithoutCode: true
    maxContainers: 1
  - hostname: fixgit
    type: nodejs@22
    startWithoutCode: true
    maxContainers: 1
    vault:
      GIT_TOKEN: { value: GIT_TOKEN_VALUE, sensitive: true }
  - hostname: fixblade
    type: php-nginx@8.5
    zeropsSetup: dev
    buildFromGit: https://github.com/zerops-recipe-apps/laravel-minimal-app
    enableSubdomainAccess: true
    maxContainers: 1
  - hostname: fixweb
    type: nodejs@22
    zeropsSetup: helloworld
    buildFromGit: https://github.com/zeropsio/recipe-nodejs-hello-world
    enableSubdomainAccess: true
    maxContainers: 1
`
	prodServices = `services:
  - hostname: web
    type: nodejs@22
    enableSubdomainAccess: true
    minContainers: 1
    maxContainers: 1
    buildFromGit: https://github.com/zeropsio/recipe-nodejs-hello-world
    zeropsSetup: helloworld
`
	ciZeropsYAML = `zerops:
  - setup: fixgit
    build:
      base: nodejs@22
      buildCommands:
        - echo built
      deployFiles: ./
    run:
      base: nodejs@22
      ports:
        - port: 3000
          httpSupport: true
      start: node server.js
`
	// The shape zcp hands a person.
	ciWorkflow = `name: deploy
on:
  push:
    branches: [main]
jobs:
  deploy:
    runs-on: ubuntu-latest
    steps:
      - uses: actions/checkout@v4
        with:
          fetch-depth: 0
      - run: curl -sSfL https://zerops.io/zcli/install.sh | sh
      - run: ~/.local/bin/zcli login "$ZEROPS_TOKEN" && ~/.local/bin/zcli push --service-id SERVICE_ID --setup fixgit
        env:
          ZEROPS_TOKEN: ${{ secrets.ZEROPS_TOKEN }}
`
	// fixtures runs in the live zcp container: fixgit gets the CI repository's
	// clone, fixblade a template whose page Laravel cannot compile.
	fixtures = `set -e
S="ssh -o BatchMode=yes -o ConnectTimeout=10 -o StrictHostKeyChecking=no -o LogLevel=ERROR"
for h in fixinit fixgit fixblade fixweb; do
  for i in $(seq 30); do $S -n $h true && break; sleep 5; done; done
for i in $(seq 30); do $S -n fixgit 'test -n "$(printenv GIT_TOKEN)"' && break; sleep 5; done
$S fixgit sh -s <<'E'
set -e
cat > /tmp/ask.sh <<'A'
#!/bin/sh
case "$1" in *Username*) echo x-access-token;; *) echo "$GIT_TOKEN";; esac
A
chmod +x /tmp/ask.sh; export GIT_ASKPASS=/tmp/ask.sh
cd /var/www; git init -q -b main; git remote add origin https://github.com/CI_REPO
git fetch -q origin; git reset -q --hard origin/main; git branch -q -u origin/main
E
$S fixblade bash -s <<'E'
set -e
cd /var/www; cp .env.example .env; php artisan key:generate --force; php artisan migrate --force
printf '\n@endif\n' >> resources/views/welcome.blade.php
E
`
	runScript = `d=$(mktemp -d) && cd "$d" && git init -q &&
git -c user.name=zcp-e2e -c user.email=e2e@zcp.invalid commit -q --allow-empty -m e2e
/var/www/e2e-test -test.v -test.timeout 9000s "$@"
echo "EXIT $?"
`
)
