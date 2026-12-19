# loggmaster

Loggmaster les loggar, finn feil, lèt ein agent vurdera kva som er kodefeil,
og sender dei du godkjenner til [nerdr](https://nerdr.app), som fiksar dei.

- **Kjelder:** Loki og loggfiler. Kvar kjelde peikar på repoet der feila hennar skal fiksast.
- **Gruppering:** Same feil står éin gong, sjølv om ID-ar, tal, tidspunkt og namn i teksten varierer.
- **Vurdering:** Ein agent (`claude`) vurderer kvar ny feiltype: kodefeil, driftsfeil, ikkje ein feil, eller usikker.
- **Feilliste:** Du godkjenner (feilen går til nerdr) eller avviser (feilen går i lista over ting som ikkje skal fiksast).
- **Skal ikkje fiksast:** Agenten slår opp i lista og seier frå når ein ny feil liknar på ein avvist. Du stadfestar.
- **Automodus:** Sender kodefeil til nerdr utan å spørja. Av som standard, med skuggemodus for å prøva han først.
- **Loggsøk:** Filtrer på tid, tekst og nivå, eller skriv LogQL direkte.

## Køyr

```sh
go build -o loggmaster ./cmd/loggmaster
./loggmaster -listen 127.0.0.1:8377 -nerdr-folder ~/develop
```

Opna adressa i nettlesaren og legg til ei kjelde under **Kjelder**.

| Flagg | Miljøvariabel | Standard | |
|---|---|---|---|
| `-listen` | `LOGGMASTER_LISTEN` | `127.0.0.1:8377` | Adressa nettsida blir servert på |
| `-db` | `LOGGMASTER_DB` | `~/.local/share/loggmaster/loggmaster.db` | Databasefila |
| `-nerdr-folder` | `LOGGMASTER_NERDR_FOLDER` | (ingen) | Mappa nerdr køyrer for. Utan ho kan ingenting sendast |
| `-nerdr-bin` | `LOGGMASTER_NERDR_BIN` | `nerdr` | nerdr-kommandoen |
| `-no-triage` | | av | Køyr aldri ein agent for vurdering: alle nye feil går uvurderte til feillista |

**Loggmaster må startast utanfor nerdr**, til dømes som systemd-teneste
(`deploy/loggmaster.service`). nerdr sitt API avviser program som nerdr
sjølv har starta, så frå ein terminal eller agent i ei nerdr-fane får
loggmaster ikkje kontakt. Ein nerdr må køyra for mappa.

**Vurderinga køyrer `claude` som kommando**, slik nerdr gjer: éi køyring
per ny feiltype, utan verktøy (`claude -p --tools ""`), med innlogginga du
alt har i kommandoen. `codex` kan ikkje veljast: loggtekst er skriven av
kven som helst som får tenesta til å logga noko, så agenten som les han,
må vera utan verktøy, og codex (0.178) tilbyr framleis modellen skal- og
agentverktøy når alt som kan slåast av, er slått av. Ingen API-nøkkel
blir brukt, og ein `ANTHROPIC_API_KEY` eller `OPENAI_API_KEY` i miljøet
blir ikkje sendt vidare til agenten. Kommandoen må finnast i `PATH` til
tenesta, som ofte er kortare enn i skalet ditt, og du må vera logga inn i
han som same brukar. Går vurderinga ikkje, blir nye feil ståande under
«Ventar på vurdering», og kan godkjennast og avvisast derifrå. Agent og
modell vel du under Innstillingar.

**Nettsida har ingen innlogging.** Server ho berre på ei adresse du stolar
på nettverket til: `127.0.0.1`, eller ei Tailscale-adresse.

## Éin installasjon per stad

Køyr éin loggmaster heime og éin på jobb, kvar ved sida av sin nerdr og med
sin eigen database. Loggar, reglar og feil blir då aldri blanda, og
jobbloggar forlèt ikkje jobbnettet (bortsett frå utdraga som agenten sender til
leverandøren sin for vurdering: slå av vurdering om det ikkje er lov).

## Tryggleik

- Løyndomar (passord, token, nøklar, JWT) og e-postadresser blir fjerna frå
  logglinjene før noko blir lagra eller sendt til ein modell. Filteret er
  mønsterbasert og fangar ikkje alt.
- Loggtekst kan vera skriven av ein angripar. I oppgåva til nerdr står alt
  som kjem frå loggane i ei merkt blokk som agenten får beskjed om å lesa
  som data. Det reduserer risikoen, men fjernar han ikkje: gje agentane i
  nerdr berre dei tilgangane dei treng, og la «aldri merge» vera sikra av
  greinvern i repoet, ikkje berre av oppgåveteksten.
- Automodus tek aldri feil som kom tilbake etter ein fiks, feil agenten er
  usikker på, eller feil som liknar på noko du har avvist.

## Utvikling

```sh
go test ./...
```

`internal/logs` normaliserer og lagar fingeravtrykk, `internal/source` les
frå Loki og filer, `internal/store` er SQLite, `internal/triage` køyrer
agenten, `internal/nerdr` snakkar med `nerdr api`, `internal/engine` bind
det saman, og `internal/web` er nettsida.
