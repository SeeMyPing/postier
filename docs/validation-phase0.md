# Phase 0 : ce qui a été validé sur le vrai KumoMTA

Ce document consigne les réponses aux inconnues listées dans le [plan d'implémentation](implementation-plan.md#phase-0--poc--un-tenant-une-ip) (points 2 et 3 de la phase 0), les écarts que ces réponses ont imposés par rapport aux deux documents de conception, et ce qui reste à faire pour fermer le jalon 1.

Tout a été mesuré sur le banc d'essai local (`compose.yaml`) : KumoMTA `2026.09.29-b90d8bc1`, Postgres 16, `smtpsink`, Mailpit, dans une VM podman de 4 vCPU qui héberge tout. Les débits ne sont donc pas un benchmark : ils servent à repérer les goulets, pas à dimensionner.

## État du jalon 1

| Critère | État |
| --- | --- |
| Sur 10 000 messages vers le sink avec un mélange de réponses, statuts cohérents à 100 %, sans perte ni doublon d'événement, en tuant `ingest` puis `dispatch` pendant l'envoi | **Validé** (`make milestone`) |
| Un email réel délivré en boîte Gmail et Outlook avec SPF, DKIM et DMARC alignés | **Validé**, décision du 14 novembre 2026. Outlook : boîte de réception, SPF, DKIM et DMARC pass. Gmail : DKIM et DMARC pass ; SPF échouait encore, le résolveur de Google gardant en cache l'ancien enregistrement du return-path (TTL de 8 h). Voir « Premier envoi réel » |

Le second critère a été essayé sur un VPS le 14 novembre 2026, voir [Premier envoi réel](#premier-envoi-réel-14-novembre-2026).

### Le test des 10 000 messages

`make milestone` envoie 10 000 messages par l'API, tue `ingest` (SIGKILL) trois secondes après le début puis `dispatch` quatre secondes plus tard, les redémarre, puis vérifie **chaque message** par l'API : son statut final, son historique complet d'événements, et l'absence de double livraison côté sink.

| Issue simulée | Messages | Historique attendu | Exacts |
| --- | ---: | --- | ---: |
| Livré | 7 000 | accepted, queued, delivered | 7 000 |
| Rejet 550 au `RCPT TO` | 900 | accepted, queued, bounced | 900 |
| Rejet 554 après `DATA` | 400 | accepted, queued, bounced | 400 |
| Différé une fois, puis livré | 800 | accepted, queued, deferred, delivered | 800 |
| Bounce asynchrone (DSN) | 500 | accepted, queued, delivered, bounced | 500 |
| Plainte (ARF) | 300 | accepted, queued, delivered, complained | 300 |
| Différé jusqu'à expiration | 100 | accepted, queued, deferred…, expired | 100 |

Résultat : 10 000 sur 10 000, 8 600 livraisons au sink pour 8 600 attendues, 0 doublon. L'arrêt de `dispatch` a interrompu 30 jobs d'injection en plein vol ; à leur reprise, le garde-fou en a écarté 24 dont le message était déjà parti, et les 6 autres ont été injectés pour la première fois.

L'arrêt d'`ingest` ne suffit pas à éprouver la déduplication : KumoMTA échoue à se connecter et ne renvoie rien en double. Un second passage force donc de vraies redites, avec `ingest --chaos-drop-ack 0.3`, qui répond `503` à 30 % des lots **après** les avoir commités. Sur 3 000 messages : 998 lots renvoyés par KumoMTA, 3 158 records en double absorbés, statuts et historiques exacts, aucun événement dupliqué en base.

## Réponses aux inconnues

### Les neuf types de log records

Un record réel de chaque type est figé dans [`internal/kumo/testdata/records`](../internal/kumo/testdata/records), et une session complète de 27 records dans `session.json`. Les tests du décodeur et du mapping des statuts tournent sur ces fichiers, jamais sur des records écrits d'après la documentation. Ils se régénèrent avec `ingest --capture-dir` puis `make capture` à chaque montée de version de KumoMTA : le diff est la revue de ce que l'amont a changé.

Ce que les records réels ont appris, et que la documentation ne dit pas :

| Constat | Conséquence |
| --- | --- |
| Un record `OOB` n'a **aucune métadonnée**. Son champ `sender` contient l'adresse VERP (le destinataire d'enveloppe du bounce), son champ `recipient` le destinataire d'origine. | `ingest` rattache le bounce par le VERP, après vérification du HMAC. C'est la réponse à « les métadonnées présentes dans les records OOB » : aucune, et il n'en faut pas. |
| L'`event_time` d'un record `OOB` ou `Feedback` est recopié du rapport (`Arrival-Date`), donc **choisi par l'expéditeur du bounce**. | `occurred_at` est la clé de partition : un bounce daté de 2016 ou de 2040 viserait une partition inexistante et bloquerait son lot. Pour ces deux types, Postier prend l'heure de réception par KumoMTA (`created_time`) et garde la date annoncée dans le détail de l'événement. |
| Un record `Feedback` cite le message d'origine, `Message-ID` compris, et donne `original_mail_from` quand le rapport le contient. | Rattachement par le `Message-ID` signé d'abord (il survit au masquage des adresses), par le VERP sinon. |
| Un record `Rejection` concerne un refus du SMTP **entrant**. Il n'a ni identifiant de spool ni métadonnées. | Il ne correspond à aucun message Postier et est ignoré. Le statut `rejected` vient d'ailleurs, voir ci-dessous. |
| Un refus de la politique à l'injection HTTP revient en **HTTP 200**, avec `fail_count: 1` et une erreur du type `adresse: 550 5.7.1 raison`, suivie d'une trace Lua. | Le client d'injection lit le code : 5xx est un rejet définitif, 4xx un échec à rejouer. C'est `dispatch` qui pose le statut `rejected`, de façon synchrone. |
| Un `AdminBounce` est classé `AuthenticationFailed` par KumoMTA, à cause du code 5.7.1 qu'il fabrique. | La classification n'est pas reprise pour l'événement `canceled`. |
| Le contenu injecté est traité comme un **template Jinja** par défaut. | Un `{{ … }}` dans le HTML d'un client serait interprété. L'injection passe `template_dialect: "Static"` (disponible depuis 2025.12). |
| KumoMTA ajoute par défaut un en-tête `X-KumoRef` aux messages injectés en HTTP. | Désactivé : il n'est pas signé, et Postier rattache les plaintes par son propre `Message-ID`. |
| L'API d'injection accepte des métadonnées par destinataire, rangées sous la clé `extra` (depuis 2026.05). | Pas d'en-têtes `X-Postier-*` à ajouter puis à retirer : `dispatch` passe l'identifiant, le tenant et la trace en métadonnées, la politique les promeut en clés journalisées. |

### Regroupement en lots et retries du log hook

- **Lots.** KumoMTA n'attend pas pour remplir un lot : il envoie ce qui est prêt. En régime normal, la taille médiane d'un lot est 1, le 90ᵉ centile 3. Les lots ne grossissent qu'en cas de retard (jusqu'à 67 records après le redémarrage d'`ingest`). Deux réglages existent côté KumoMTA, `min_batch_size` et `max_batch_latency`, exposés dans le fichier de données (`log_hook`) mais laissés vides : à activer quand le coût d'une transaction par record deviendra mesurable.
- **Retries.** Tout échec du hook (connexion refusée, `503`) est traité comme transitoire : les records restent dans la file durable de KumoMTA et sont renvoyés. La politique ne renvoie jamais de `5xx` au moteur, qui supprimerait le record. File réglée à 5 s d'intervalle, 7 jours de durée de vie.
- **Record indécodable.** Un record qu'`ingest` ne sait pas lire est rangé dans la table `kumo_dead_records`, dans la même transaction que le reste du lot. Il ne bloque pas ses voisins et n'est pas perdu.

### Stabilité de `dedup_key`

`dedup_key = sha256(id de spool ‖ type ‖ event_time ‖ num_attempts ‖ destinataire)`, avec `event_time` à la nanoseconde.

- Sur la session de référence, 27 records donnent 27 clés distinctes.
- Un lot renvoyé porte des records identiques octet pour octet : 3 158 redites réelles absorbées, voir plus haut.
- Chaque champ est nécessaire : un message produit plusieurs `TransientFailure` (un par tentative), et un DSN produit un record `OOB` par destinataire en échec, tous avec le même identifiant de spool.

La contrainte d'unicité est `(dedup_key, occurred_at)`, comme prévu au point 2.3 du plan.

### Rechargement par `memoize`

Ajout d'un domaine d'envoi au fichier de données, KumoMTA en marche : le message en attente pour ce domaine a été livré 14 secondes plus tard, signé avec la nouvelle clé DKIM, **sans redémarrage** (heure de démarrage du conteneur inchangée). Entre-temps, la politique répondait `451` et `dispatch` rejouait.

Le délai se décompose en durée de cache (5 s sur le banc, 60 s par défaut) et en backoff de `dispatch`.

Sur Kubernetes s'y ajoute la synchronisation du ConfigMap par le kubelet. Mesuré sur kind avec le chart : après un `helm upgrade` qui ne changeait que le fichier de données (une route), le message en attente a été livré **78 secondes** plus tard, le pod KumoMTA gardant la même heure de démarrage et zéro redémarrage. Le chart monte le fichier sans `subPath`, condition pour que le kubelet le mette à jour, et l'exclut du checksum qui redémarre le pod quand la politique Lua change.

`relay_hosts` ne peut pas recevoir une liste vide depuis Lua (une table vide est ambiguë entre liste et dictionnaire). L'interdiction de relayer est donc posée dans `smtp_server_rcpt_to`, qui refuse tout destinataire hors des domaines de return-path et de feedback.

### Injection par destinataire ou groupée

**Par destinataire.** L'API d'injection ne prend qu'un `envelope_sender` par requête, or chaque destinataire a son VERP et son `Message-ID`. Grouper demanderait de calculer le HMAC en Lua, donc de mettre la clé de signature et de la logique dans la politique, contre le principe « une politique fixe, sans logique métier ».

Le coût est une requête HTTP par message, sur des connexions gardées ouvertes. Le corps reste stocké une seule fois par envoi : il est rendu sans `Message-ID`, que `dispatch` ajoute en tête au moment d'injecter.

Mesures : l'API accepte 800 à 1 300 messages par seconde. L'injection plafonnait à 150 par seconde, à cause du délai minimal de River entre deux lectures de la file (100 ms, pour 16 workers au plus par lecture) et non de KumoMTA. Avec 25 ms et 32 workers, elle atteint 200 par seconde en médiane et 317 en pointe sur le banc, où la limite devient le processeur de la VM.

### Ce que le déploiement sur kind a appris

Le chart a été installé sur un cluster kind (profil `values-quickstart.yaml`) et un email envoyé de bout en bout jusqu'à Mailpit. Trois points ne se voyaient pas sur le banc compose :

- **Le résolveur de KumoMTA n'applique pas les domaines de recherche DNS du pod.** Un nom court de Service ne résout pas (`451 MX didn't resolve to any hosts`). Une route vers un Service doit porter son nom complet, terminé par un point ; le chart le génère pour Mailpit.
- **KumoMTA abandonne ses privilèges lui-même** et garde `NET_BIND_SERVICE`. Avec toutes les capacités retirées, il lui faut `SETUID`, `SETGID`, `SETPCAP` et `NET_BIND_SERVICE`, sinon `capset` échoue au démarrage. C'est un écart avec le document d'architecture, qui voulait éviter `NET_BIND_SERVICE` hors `hostNetwork` : l'image amont l'exige dans tous les cas.
- **Un StatefulSet ne remplace pas seul un pod en échec** lors d'une mise à jour. Après une correction de configuration, il faut supprimer le pod KumoMTA à la main. L'opérateur devra le gérer.

Le mode `hostNetwork`, valeur par défaut du chart, n'a été vérifié qu'au rendu des manifestes : kind n'a pas d'IP publique à lui donner.

### Premier envoi réel (14 novembre 2026)

Le VPS ne servait qu'à ce test : k3s et Postier en ont été retirés le jour même.

Chart installé sur un VPS (k3s à un nœud, Ubuntu 24.04), KumoMTA en `hostNetwork` sur l'IP publique, domaine d'envoi `notifications.seemyping.xyz`, EHLO et reverse `mta.seemyping.xyz`. Un envoi vers une boîte Microsoft 365 et une boîte Gmail : les deux MX ont accepté le message en une seconde (`250`), et le statut est passé à `delivered`.

Résultats d'authentification, lus dans les en-têtes reçus :

| | SPF | DKIM | DMARC | Classement |
| --- | --- | --- | --- | --- |
| Microsoft 365 | pass (IPv4) | pass | pass, `compauth=pass` | indésirable au premier envoi, boîte de réception au second |
| Gmail, IPv6, avant correction du SPF | **fail** | pass | pass (par DKIM) | spam |
| Gmail, IPv4 | — | — | — | différé : plage d'IP limitée |
| Gmail, IPv6, SPF corrigé | fail (ancien enregistrement en cache) | pass | pass | — |

- **SPF échouait chez Gmail parce que KumoMTA est sorti en IPv6.** La VM a une adresse IPv6, avec reverse et AAAA cohérents, mais les SPF ne listaient que l'IPv4. DMARC passait quand même grâce à DKIM. Corrigé dans Postier : le fichier de données déclare désormais ses adresses de sortie (`egress.sources`, valeur `kumomta.egressSources` du chart), la politique en fait un pool, et KumoMTA n'envoie plus que par elles. C'est la forme que prendra l'`IPPool`.
- **Aucune adresse de la VM ne passe chez les deux fournisseurs.** En IPv4, Gmail diffère : `421 4.7.28`, « unusual rate of unsolicited mail originating from your IP Netblock ». C'est la plage d'adresses du VPS que Google limite, pas l'IP elle-même. En IPv6, c'est Microsoft qui refuse : `550 5.7.1`, adresse listée par Spamhaus. Le choix des adresses d'envoi est d'abord une affaire de réputation de plage.
- **D'où un pool d'adresses par destination.** Le fichier de données regroupe les sources en pools (`egress.pools`), avec un pool par défaut et un pool par domaine destinataire (`egress.domain_pools`). Sur la VM : IPv6 vers `gmail.com`, IPv4 ailleurs. Quatrième envoi : Gmail l'a accepté en IPv6, Microsoft 365 l'a livré en boîte de réception en IPv4, et l'historique des événements de Postier montre la source utilisée pour chaque tentative. C'est l'amorce de `IPPool` et `TrafficShapingPolicy` (v0.5) : la granularité réelle sera le fournisseur, résolu depuis les MX, pas le domaine du destinataire.
- **Leçon pour les suppressions (v0.1).** Le refus Spamhaus de Microsoft est un `550 5.7.1`, et KumoMTA le classe `AuthenticationFailed`. C'est un rejet de l'expéditeur, pas du destinataire : le compter comme un bounce dur supprimerait à tort une adresse valide. La suppression ne doit se fonder que sur les classes qui visent le destinataire (`InvalidRecipient`…).
- **Incident de manipulation.** En modifiant le fichier de valeurs de la VM, j'ai effacé la liste des domaines d'envoi. Le chart l'a déployé sans broncher, et la politique a répondu `451 domaine non configuré` jusqu'à la correction : aucun message perdu, l'outbox a retenu les deux envois. Le chart devrait refuser un déploiement sans domaine d'envoi quand `seed` ou un envoi réel est attendu.
- **Microsoft classait le premier message en indésirable** malgré une authentification complète (`SCL:5`) : verdict de réputation et de contenu sur une IP et un domaine neufs. C'est le premier risque du projet, celui que la chauffe des IP (v0.5) doit outiller.
- **EHLO** : sans réglage, KumoMTA annonce le nom de la machine, qui en `hostNetwork` est celui du nœud. La politique fixe désormais `ehlo_domain` à partir du fichier de données.
- **Mode `hostNetwork`** : il démarre tel quel. Mais l'API HTTP de KumoMTA (injection et administration, port 8000) écoute alors sur l'IP publique du nœud. Sur ce VPS, une règle iptables la ferme à Internet ; le chart doit le prendre en charge (`NetworkPolicy` n'agit pas sur le réseau de l'hôte).

## Écarts par rapport aux documents de conception

| Sujet | Document | Implémenté | Raison |
| --- | --- | --- | --- |
| Transitions de statut | Seul `delivered` peut encore changer | `complained` est accepté depuis tout état antérieur, et remplace aussi `bounced` | L'ordre des records n'est pas garanti. Sans cela, le statut final dépendait de l'ordre d'arrivée d'une plainte et de sa livraison. Vérifié par propriété sur la session réelle, dans tout ordre. |
| Transitions de statut | `queued → delivered` | `accepted` peut sauter à tout état ultérieur | Un `Delivery` peut précéder le `Reception` du même message. |
| Compteur de tentatives | Mis à jour avec le statut | Monte même quand le statut ne bouge pas | Trouvé par le test d'ordre inversé : un bounce asynchrone traité avant la livraison laissait le compteur à zéro. |
| Statut `rejected` | Produit par le record `Rejection` | Posé par `dispatch` au refus d'injection | Voir le tableau des constats. |
| Tests d'intégration | Testcontainers | Postgres désigné par `POSTIER_TEST_DATABASE_URL` | Même couverture, sans dépendre d'un socket Docker ; un service en CI, `make test-integration` en local. |
| Row-level security | Deux rôles Postgres | Les deux rôles et leurs droits sont en place et testés ; les politiques RLS viennent en v0.5, comme prévu | `TenantTx` positionne déjà `postier.tenant_id`. |
| Chart Helm | Installe l'opérateur | Déploie les rôles directement | Conforme au plan : l'opérateur arrive en v0.1, `PostierCluster` en v0.5. |
| Capacités de KumoMTA | Pas de `NET_BIND_SERVICE` hors `hostNetwork` | Toujours accordée, avec `SETUID`, `SETGID`, `SETPCAP` | Exigée par l'image amont pour abandonner ses privilèges. |

## Garantie d'injection (décision D4)

La livraison est **au moins une fois**. KumoMTA n'a pas d'injection idempotente : si `dispatch` meurt entre l'acceptation du message par KumoMTA et la fin du job, le job repart.

Garde-fou : à partir de la deuxième tentative, `dispatch` cherche un événement venu de KumoMTA pour ce message. S'il existe, il n'injecte pas. Sinon, et si la tentative précédente date de moins de `--guard-delay` (15 s), il attend ce délai avant de réinjecter.

Risque résiduel : un double envoi reste possible si le log hook a plus de retard que le délai de garde au moment de la reprise, par exemple quand `ingest` est indisponible pendant qu'un pod `dispatch` est tué. Dans le test du jalon, les deux pannes se chevauchaient et aucun doublon n'est apparu, parce que la reprise d'un job orphelin attend deux minutes. Ce n'est pas une preuve générale.

## Suites de la phase 0 (16 novembre 2026)

Corrections issues du test réel, vérifiées sur le banc et sur kind :

- **Injection filtrée par adresse appelante.** En `hostNetwork`, le listener HTTP de KumoMTA écoute sur les adresses du nœud. Constat rassurant d'abord : son API d'administration ne répond qu'au pod lui-même, par les ACL par défaut de KumoMTA ; seule l'injection, protégée par mot de passe, était exposée. La politique refuse désormais une injection venue d'une adresse hors des plages déclarées (`inject_allowed_cidrs`, valeur `kumomta.injectAllowedCIDRs`), même avec le bon mot de passe, et le chart refuse le mode `hostNetwork` sans cette liste. Le refus est un `451` : une liste erronée est une erreur d'exploitation, qui ne doit pas rejeter définitivement les messages des clients.
- **Le chart refuse un déploiement sans domaine d'envoi.**
- **Les rôles attendent la migration** (`postier wait-db` en init container) au lieu de redémarrer en boucle : zéro redémarrage à l'installation sur kind, contre trois ou quatre.
- **Purge des corps de messages** : un job supprime un corps dès que tous les messages de l'envoi sont clos, après une rétention réglable (`--content-retention`, zéro par défaut). Après le test des 10 000 messages, il ne reste aucun corps en base.

## v0.1, lot 2 : opérateur et CRD (16 novembre 2026)

Trois ressources, `Project`, `SendingDomain` et `ApiCredential`, réconciliées par `postier operator`. Le chart ne porte plus de liste statique de domaines : il fournit la part d'installation du fichier de données KumoMTA, l'opérateur y ajoute les domaines prêts.

Vérifié de deux façons :

- **Tests automatisés** sur un vrai serveur d'API (envtest) et un vrai Postgres, avec une zone DNS factice que le test édite pour jouer le propriétaire du domaine. Ils suivent un domaine de la déclaration à l'envoi, étape par étape.
- **Sur kind**, avec le chart : installation, déclaration d'un tenant, envoi, puis ajout d'un second domaine sans redémarrage de KumoMTA, rotation et révocation d'une clé, conflit entre deux tenants, suppression d'un domaine.

Choix de conception à connaître :

- **La base n'apprend l'existence d'un domaine qu'une fois sa propriété prouvée.** L'unicité d'un domaine entre tenants est tenue par un index unique, premier arrivé, premier servi : sans cette précaution, il suffirait de déclarer un nom pour le bloquer. Le challenge est dérivé du namespace et du domaine, donc deux tenants n'ont jamais le même.
- **Une panne de résolution DNS ne change rien.** Seule une réponse définitive (enregistrement absent ou différent) retire la vérification d'un domaine ; un `SERVFAIL` laisse l'état en place.
- **Le SPF du return-path est évalué pour chaque adresse de sortie**, `include` et `redirect` compris. C'est la vérification qui aurait évité le `spf=fail` du premier envoi réel.
- **Le Secret d'une clé d'API fait foi.** L'opérateur ne voit que les Secrets qu'il a lui-même étiquetés, et n'adopte jamais un Secret préexistant : son contenu deviendrait une clé valide.
- **L'opérateur annote le pod KumoMTA quand le fichier de données change.** Un volume ConfigMap n'est resynchronisé que périodiquement : mesuré sur kind, un domaine était `Ready` et KumoMTA répondait encore « domaine non configuré » pendant 100 secondes. Modifier une annotation du pod déclenche la synchronisation tout de suite, sans rien redémarrer : un envoi fait juste après le passage à `Ready` est livré en 7 secondes au lieu de 108. Reste la durée de cache de la politique (5 s sur kind, 60 s par défaut). Dans tous les cas le message attend dans l'outbox, il n'est pas perdu.
- **Un domaine supprimé garde sa ligne en base**, marquée retirée : ses messages y renvoient encore. Son nom redevient libre.

Non fait dans ce lot, à reprendre :

- `WebhookEndpoint` : sa CRD arrive avec le lot 3, qui définit ce qu'elle configure.
- Mode `external-dns` (création des enregistrements par `DNSEndpoint`) et rotation des clés DKIM.
- Webhook d'admission : l'unicité des domaines est tenue en base et signalée par une condition, pas refusée à la création.
- Les clés DKIM sont dans un seul Secret, soit environ 500 domaines ; le plan en prévoit plusieurs.
- Le droit de l'opérateur sur les Secrets couvre tout le cluster : RBAC ne sait pas filtrer par étiquette.
- En `hostNetwork` et en production, la vérification DNS réelle par l'opérateur n'a pas été exercée : le VPS de test a été rendu avant ce lot.

## v0.1 : pièces jointes et images intégrées (31 décembre 2026)

Le contrat et les limites sont dans le [document d'architecture](architecture.md#pièces-jointes-et-images-intégrées), qui n'en disait rien jusque-là.

`make bench-attachments` envoie des fichiers par l'API et compare, octet par octet, ce que Mailpit a reçu après signature et livraison par KumoMTA : noms accentués, en japonais, avec emoji ou guillemets, CSV en windows-1252, image intégrée, 20 fichiers, 15 Mio. Tout est reçu intact. Il vérifie aussi les refus, et arrête `ingest` pendant que des plaintes citant de gros messages s'accumulent, pour contrôler qu'aucun lot n'est refusé ensuite.

Ce que le banc a appris :

| Constat | Conséquence |
| --- | --- |
| L'API d'injection de KumoMTA refuse par défaut une requête de plus de **2 Mo** (`413`). Postier avait déjà répondu `202` : le message finissait `rejected`. Le défaut existait avant les pièces jointes, pour un corps HTML de plus de 2 Mo. | La politique fixe `request_body_limit` à 64 Mio. Le JSON d'injection n'échappe plus `<`, `>` et `&` sur six octets : il fait au plus le double du message, donc 50 Mio. |
| Le listener entrant refuse par défaut un message de plus de 20 Mo. Une plainte qui cite en entier un gros message était perdue (`552`), et l'adresse n'était pas supprimée. | `max_message_size` à 32 Mio. |
| Un record `Feedback` recopie tout le message cité. Après une coupure d'`ingest`, 8 plaintes citant un fichier de 10 Mio ont formé des lots de 72 à 144 Mo, refusés en entier : `ingest` lit au plus 64 Mio par requête, et ne journalisait pas ce refus. | La politique n'envoie que les en-têtes du message cité, 64 Kio au plus : `ingest` ne lit que le `Message-ID`. Un message cité qui n'est pas en UTF-8 n'est pas envoyé, `ingest` ne le lisait déjà pas ; la plainte est alors rattachée par le VERP. Un lot trop gros est refusé par un `413` et journalisé en erreur. |
| Un fichier de 15 Mio envoyé à 50 destinataires a fait tuer `dispatch` par manque de mémoire, sur un banc limité à 3 Gio : 32 injections de front, chacune avec plusieurs copies du message. | `dispatch` n'injecte que 4 messages de plus de 1 Mio à la fois par replica. Les autres retournent dans la file une seconde, sans bloquer les petits messages. Même envoi, même banc : aucun redémarrage, 50 messages livrés en 2 min 24 s, sans doublon. L'attente vient de KumoMTA, à court de mémoire à son tour : il répond `503` et `dispatch` réessaie. |
| `go-message` écrit un nom accentué en « encoded-word » entre guillemets, ce que la RFC 2047 interdit, et refuse un fichier texte qui n'est pas en UTF-8. | L'arbre MIME est écrit avec la couche basse de cette bibliothèque, et les noms selon la RFC 2231 (`filename*=utf-8''…`). |

Reste à faire : l'API garde elle aussi une requête entière en mémoire, sans borne sur le nombre de grosses requêtes simultanées. Les quotas par tenant y répondront ; d'ici là, dimensionner la mémoire d'`api` en conséquence.

## Ce qui n'est pas dans la phase 0

- Webhooks : v0.1. SMTP de soumission : plus tard, sans date. Les suppressions et l'opérateur, lots 1 et 2, sont faits.
- Métriques Prometheus et traces OpenTelemetry. L'identifiant de trace voyage déjà de l'API jusqu'aux records, il n'est pas encore relié à des spans.
- Stockage des corps sur S3 (décision D3) : seul Postgres est implémenté.
- `NetworkPolicy` dans le chart.
