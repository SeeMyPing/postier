# Postier

Plateforme d'email transactionnel auto-hébergée, native Kubernetes. Postier confie la livraison SMTP à [KumoMTA](https://kumomta.com) et apporte ce qui lui manque : une API, un état par message, et bientôt les suppressions, les webhooks et un opérateur.

> **État : phase 0 (PoC), un tenant, une IP.** Le chemin complet fonctionne : API REST, outbox, injection, livraison, retour des événements, statuts. Ce n'est pas prêt pour la production. Voir [ce qui a été validé](docs/validation-phase0.md) et la [feuille de route](docs/implementation-plan.md#4-phases).

- [Architecture](docs/architecture.md)
- [Plan d'implémentation](docs/implementation-plan.md)
- [Validation de la phase 0](docs/validation-phase0.md) : ce qui a été mesuré sur le vrai KumoMTA, et les écarts qui en découlent

## Comment ça marche

```text
client ──► postier api ──► Postgres ──► postier dispatch ──► KumoMTA ──► MX destinataire
                              ▲                                 │
                              └──────── postier ingest ◄────────┘  log records
```

1. `postier api` valide la requête et écrit, dans une seule transaction, un message par destinataire, son événement `accepted` et son job d'injection. Le `202` ne part qu'après le commit.
2. `postier dispatch` prend les jobs et injecte dans KumoMTA, avec un return-path et un `Message-ID` signés.
3. KumoMTA signe en DKIM et livre. Chaque étape produit un log record, envoyé à `postier ingest`.
4. `postier ingest` transforme les records en événements et fait avancer le statut. Un statut ne recule jamais, quel que soit l'ordre d'arrivée des records.

Postgres porte tout l'état. Les trois rôles sont sans état et se remplacent sans perte.

## Essayer en local

Il faut Go 1.27, et Docker ou Podman avec compose.

```bash
make bench-up
```

Le banc démarre Postgres, KumoMTA, les trois rôles, Mailpit et `smtpsink`. Rien n'en sort : toutes les destinations sont routées vers Mailpit, et `*@sink.test` vers `smtpsink`.

Envoyer un email (la clé est une valeur de développement publique, définie dans `compose.yaml`) :

```bash
curl -X POST http://localhost:8080/v1/emails -H "Authorization: Bearer pst_test_siyd5ddj_E8h8Jtb0LlgMfGZXzBmgyeX5diTL9iQQraCQV9EDJbU" -H "Content-Type: application/json" -d '{"from":"Acme <no-reply@acme.test>","to":["vous@example.org"],"subject":"Bonjour","html":"<p>Ça marche.</p>"}'
```

Le message apparaît dans Mailpit, sur <http://localhost:8025>. La réponse donne un identifiant par destinataire, à suivre avec `GET /v1/emails/{id}` et `GET /v1/emails/{id}/events`. La spec OpenAPI est servie sur <http://localhost:8080/openapi.yaml>.

### Simuler des échecs

`smtpsink` décide de sa réponse d'après la partie locale du destinataire :

| Destinataire | Effet | Statut final |
| --- | --- | --- |
| `ok@sink.test` | accepté | `delivered` |
| `550@sink.test` | rejet 550 au `RCPT TO` | `bounced` |
| `data-554@sink.test` | rejet 554 après `DATA` | `bounced` |
| `defer2-x@sink.test` | 451 deux fois, puis accepté | `delivered` |
| `421@sink.test` | 421 à chaque essai | `expired` |
| `oob-x@sink.test` | accepté, puis bounce asynchrone (DSN) | `bounced` |
| `fbl-x@sink.test` | accepté, puis plainte (ARF) | `complained` |

Ses compteurs sont sur <http://localhost:8026/stats>.

### Suppressions

Postier cesse d'écrire à une adresse quand elle n'existe pas, quand son propriétaire s'est plaint, ou quand vous l'ajoutez à la main. Un envoi vers une adresse supprimée réussit quand même : son message est créé au statut `suppressed`, et rien ne part.

| Cause | Durée | Portée |
| --- | --- | --- |
| Bounce dur : boîte inexistante ou désactivée, domaine sans MX | permanente | projet |
| Plainte (rapport ARF) | permanente | tout le tenant |
| 3 messages en échec en 7 jours pour boîte pleine | 7 jours | projet |
| Ajout par l'API | au choix | projet, ou tenant avec une clé `admin` |

Seuls les refus qui visent le destinataire comptent. Un `550` dû à l'IP d'envoi (liste noire) ou au contenu fait échouer le message sans toucher à l'adresse.

`GET`, `POST /v1/suppressions` et `DELETE /v1/suppressions/{id}` demandent une clé portant la portée `suppressions`. Essayez sur le banc : envoyez deux fois à `550@sink.test`, le second message sera `suppressed`.

## Sur Kubernetes

Sur un cluster kind local, avec Mailpit comme destination :

```bash
make quickstart
```

Le script crée le cluster, charge l'image, installe le chart avec le profil `values-quickstart.yaml`, déclare un tenant d'exemple et affiche sa clé d'API. Il n'écrit pas dans votre kubeconfig : les accès du cluster sont dans `.quickstart/kubeconfig`.

Le chart [`deploy/helm/postier`](deploy/helm/postier) déploie les rôles, l'opérateur, KumoMTA et, par défaut, un Postgres à une instance sans sauvegarde, suffisant pour essayer. Par défaut KumoMTA tourne en `hostNetwork` sur un nœud dédié (label et taint `postier.dev/mta`), le mode d'egress simple pour une IP.

### Déclarer qui envoie

La configuration se fait par ressources Kubernetes, que l'opérateur traduit en lignes Postgres, en clés DKIM et en configuration KumoMTA. Le namespace est le tenant.

| Ressource | Ce qu'elle déclare | Ce que fait l'opérateur |
| --- | --- | --- |
| `Project` | une application ou un environnement | crée le projet en base |
| `SendingDomain` | un domaine d'expédition | génère la clé DKIM, liste les enregistrements DNS à publier, les vérifie, puis autorise l'envoi |
| `ApiCredential` | une clé d'API et ses portées | génère la clé dans un Secret du même namespace, n'en garde que le hash |
| `WebhookEndpoint` | une URL HTTPS et les types d'événements à lui envoyer | génère le secret de signature dans un Secret du même namespace s'il est absent, et enregistre l'endpoint. **Les webhooks ne sont pas encore envoyés** |

[`deploy/examples/acme.yaml`](deploy/examples/acme.yaml) déclare les trois premières :

```bash
kubectl apply -f deploy/examples/acme.yaml
```

Un domaine ne peut envoyer qu'une fois son DNS vérifié. Les enregistrements à publier sont dans son statut :

```bash
kubectl -n acme get sendingdomain notifications -o jsonpath='{range .status.requiredRecords[*]}{.type}{"\t"}{.name}{"\t"}{.value}{"\n"}{end}'
```

L'opérateur interroge directement les serveurs autoritaires de la zone, sans passer par un cache. Il vérifie le challenge de propriété, la clé DKIM, le MX du return-path et que son SPF couvre **toutes** les adresses d'envoi, IPv6 comprise. `kubectl -n acme get sendingdomains` montre où en est chaque domaine.

- **Un domaine appartient à qui le prouve.** Deux tenants peuvent déclarer le même domaine ; chacun reçoit son propre challenge, et seul celui qui le publie obtient le domaine.
- **Rotation d'une clé d'API** : supprimez son Secret, l'opérateur en émet une nouvelle et l'ancienne cesse de fonctionner.
- **Révocation** : supprimez l'`ApiCredential`.
- **Nouveau domaine** : il est pris en compte sans redémarrer KumoMTA, dans la minute (la durée de cache de la politique). Un envoi fait entre-temps n'est pas perdu : il attend dans l'outbox.

Un `WebhookEndpoint` s'abonne aux événements d'un projet :

```yaml
apiVersion: postier.dev/v1alpha1
kind: WebhookEndpoint
metadata:
  name: events
  namespace: acme
spec:
  projectRef:
    name: shop
  url: https://hooks.acme.example/postier
  eventTypes: [email.delivered, email.bounced, email.complained]
```

Son secret de signature est dans le Secret `events`, clé `signing-secret`, au format [Standard Webhooks](https://www.standardwebhooks.com). Pour fournir le vôtre, créez d'abord un Secret avec cette clé et donnez son nom dans `spec.secretName` : l'opérateur l'utilise sans le modifier. Supprimer la ressource arrête les envois et garde l'historique des livraisons.

**Mise à jour du chart** : `helm upgrade` n'installe pas les nouvelles CRD. Appliquez-les avant, sinon l'opérateur redémarre en boucle :

```bash
kubectl apply -f deploy/helm/postier/crds
```

### Envoyer un email réel

Il faut une IP publique dont le PTR correspond au nom EHLO, et le port 25 sortant ouvert. Installez le chart avec, au minimum (voir [`ci/production-values.yaml`](deploy/helm/postier/ci/production-values.yaml)) :

- `kumomta.hostname` : le nom EHLO, celui du reverse DNS ;
- `kumomta.injectAllowedCIDRs` : le réseau des pods du cluster, obligatoire en `hostNetwork` ;
- `kumomta.egress` : les adresses de sortie. Sur une machine à double pile, sans ce réglage, le noyau peut sortir en IPv6 alors que le SPF ne couvre que l'IPv4.

Déclarez ensuite un `SendingDomain` et publiez les enregistrements de son statut.

## Développement

```bash
make help              # toutes les cibles
make test              # tests unitaires, avec le détecteur de courses
make test-integration  # idem, plus les tests sur un vrai Postgres
make lint              # golangci-lint
make generate          # sqlc, OpenAPI, copie de la politique dans le chart
make milestone         # 10 000 messages pendant qu'ingest et dispatch sont tués
```

Sans `POSTIER_TEST_DATABASE_URL`, les tests d'intégration sont ignorés : `make test` ne couvre donc ni l'idempotence concurrente, ni les droits des rôles Postgres, ni le rejeu de la session réelle en base.

### Organisation

```text
api/v1alpha1/        types des ressources Kubernetes (Project, SendingDomain, ApiCredential, WebhookEndpoint)
cmd/postier/         le binaire : api | dispatch | ingest | operator | migrate | wait-db | seed | dkim
internal/domain/     types purs : statuts et transitions, identifiants, adresses, signatures
internal/accept/     pipeline d'acceptation : auth, validation, idempotence, outbox
internal/render/     construction MIME
internal/store/      Postgres : pools app et system, requêtes sqlc, migrations
internal/queue/      River : injection et tâches périodiques
internal/kumo/       tout ce qui dépend de KumoMTA : client, log records, fichier de données
internal/dispatch/   injection, garde-fou contre le double envoi
internal/ingest/     log records vers événements, statuts et suppressions
internal/suppression/ gestion de la liste de suppression par l'API
internal/httpapi/    API REST, générée depuis openapi/postier.yaml
internal/controller/ réconciliateurs de l'opérateur
internal/dnscheck/   vérification DNS : serveurs autoritaires, DKIM, SPF, DMARC
kumo/policy/         politique Lua de KumoMTA, fixe
db/                  migrations et requêtes SQL
deploy/              chart Helm, banc compose
test/                smtpsink, test du jalon, capture des records de référence
```

Le format des log records de KumoMTA est testé sur des records réels, capturés sur la version épinglée (`internal/kumo/testdata`). À chaque montée de version : relancer la capture avec `postier ingest --capture-dir`, puis `make capture DIR=…`, et relire le diff.

### CI et releases

- [`checks.yml`](.github/workflows/checks.yml) regroupe les vérifications : golangci-lint, code généré à jour, tests avec Postgres, fuzzing, govulncheck, REUSE, chart Helm, build de l'image.
- [`pr.yml`](.github/workflows/pr.yml) lance ces vérifications sur les pull requests, une fois que le mainteneur a approuvé l'exécution (environnement `pr-tests`, avec relecteur obligatoire). Le code de la PR tourne sans secret, avec un jeton en lecture seule. Le job `ready` est le seul check exigé pour fusionner dans `main`.
- [`build.yml`](.github/workflows/build.yml) tourne à chaque fusion dans `main` : vérifications, puis une pré-release `sha-<commit court>` avec les binaires, le chart packagé, `SHA256SUMS` et l'image `ghcr.io/seemyping/postier:sha-<commit court>` (et `:main`). Sur un tag `v*`, il publie la release stable et l'image `:X.Y.Z`, `:X.Y`, `:latest`.
- [`release.yml`](.github/workflows/release.yml) publie une version stable à la demande, depuis `main`. Il vérifie que *Build* a réussi sur le commit, calcule la version suivante, crée le tag, puis lance *Build* sur ce tag.

```bash
gh workflow run release.yml -f bump=patch      # ou minor / major
gh workflow run release.yml -f version=v1.0.0  # version explicite
```

Côté dépôt : `main` n'accepte que des PR dont le check `ready` est vert (ruleset *Protect main*). Les tags `v*` ne peuvent être ni déplacés ni supprimés (*Protect release tags*). Seules les actions GitHub, `docker/*`, `fsfe/reuse-action` et `azure/setup-helm` sont autorisées, épinglées par SHA. Dependabot met à jour chaque semaine les actions, les modules Go et les images du Dockerfile.

## Licence

Le serveur est sous [AGPL-3.0-only](LICENSE). Chaque fichier porte son en-tête SPDX, vérifié par [REUSE](https://reuse.software) en CI. Les SDK et les exemples seront publiés sous licence permissive.

L'auteur se réserve le droit de proposer aussi Postier sous d'autres conditions, dont une offre hébergée. Les contributions externes demanderont donc un accord de contribution (CLA), pas encore en place : d'ici là, elles ne peuvent pas être fusionnées. Les tickets, eux, sont bienvenus.
