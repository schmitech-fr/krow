# READY 2 PROD

> **Statut : intégralement livré le 2026-08-01.** Les neuf chantiers ci-dessous sont implémentés,
> testés et documentés — voir le CHANGELOG pour le détail de chacun et ce qu'il a coûté. Ce document
> reste tel qu'il a été écrit : c'est le raisonnement qui a produit le travail, et le relire à côté
> du code est plus utile qu'une liste de cases cochées.
>
> Deux choses ont été *refusées* en cours de route et méritent d'être lues avec le reste :
> restreindre le 443 des dépendances à l'hôte de l'index (§5) — impossible sans une politique qui
> périme en quelques heures derrière un CDN — et supprimer le CronJob quand un CR `Definition` est
> supprimé (§6), parce qu'arrêter du travail planifié reste un acte explicite ici. Les deux sont
> dans le CHANGELOG sous « Rejected », avec la raison.
>
> Une seule décision de §9 a été prise autrement que proposé : `inventoryArgs` n'a pas été supprimé,
> il est devenu du sucre que le loader désucre en contribution. Une seule mécanique, et la forme
> lisible du cas courant conservée.

Revue critique de krow face à AWX, et le plan de travail qui en découle.

Écrit le 2026-07-31 après lecture de `internal/krow/model`, `internal/krow/emit`,
`internal/krow/apply`, `catalog/ansible-2.21.yaml` et les goldens.

Ce document est une liste de travail, pas un audit de qualité. Il ne conteste pas le razor
— il pointe les endroits où le produit ne tient pas encore la promesse qu'il affiche, et
ceux où AWX gagne pour des raisons structurelles qu'il faut assumer par écrit plutôt que
laisser découvrir.

---

## Résumé exécutable

| # | Chantier | Coût | Dans le razor ? | Bloquant prod ? |
|---|---|---|---|---|
| 1 | PLAY RECAP parsé à l'archivage → résultats par hôte | S | oui | non, mais c'est le delta AWX le plus visible |
| 2 | Câbler `machine-ssh` de bout en bout (clé, user, known_hosts, passphrase) | M | oui | **oui** |
| 3 | Credential `vault-password` + `--vault-password-file` | S | oui | **oui** |
| 4 | Contributions d'argv au lancement (`--limit`, `--tags`, `--check`) | M | oui | oui pour l'exploitation |
| 5 | Pin des collections Galaxy + versions résolues archivées | S | oui | oui, avant SBOM/cosign |
| 6 | CRD avant GitLab | L | oui | non, mais c'est le différenciateur |
| 7 | Non-objectifs écrits dans le README | S | oui | non |
| 8 | SSO (OIDC) | L | oui | **oui** pour toute cible AWX |

S ≈ une journée, M ≈ quelques jours, L ≈ un projet.

---

## Ce qui tient et ne doit pas bouger

Quatre propriétés qu'AWX **ne peut pas** avoir, pas « fait différemment » :

- **Produit éteint, planification intacte.** Le dispatcher d'AWX est dans le produit ;
  AWX à l'arrêt, plus rien ne se déclenche. Ici `kube-controller-manager` continue. C'est
  la justification entière du projet.
- **`suspend`, `concurrencyPolicy`, `activeDeadlineSeconds`, `backoffLimit` sont des
  champs**, pas du code. AWX réimplémente chacun dans son ORM, avec l'état et les bugs
  d'état correspondants.
- **Le rapport au secret est meilleur, pas seulement différent.** AWX *chiffre* les
  credentials dans sa base — donc les déchiffre, donc les lit, donc sa base est une cible.
  `CredentialSpec` (`internal/krow/model/library.go:115`) n'a aucun champ capable de
  contenir une valeur, et `TestSecretTypesAppearOnlyInThisPackage` le prouve en parcourant
  le repo. Vérifiable, pas promis.
- **`DefaultMode: 0400`** sur les volumes de secrets (`internal/krow/emit/emit.go:100`).
  Détail, mais c'est exactement ce qui fait échouer un run SSH quand on l'oublie.

---

## 1. PLAY RECAP parsé à l'archivage

**Le problème.** AWX parse le flux d'événements en résultats par hôte et par tâche. Ce que
les gens lisent après un run sur 200 hôtes, c'est le tableau ok / changed / unreachable /
failed — pas 40 000 lignes de log. krow archive du texte, avec un `levelPattern` pour la
coloration (`catalog/ansible-2.21.yaml`, section `logs`). Un run Ansible dans krow a deux
issues, `Succeeded` / `Failed`, quand Ansible en a produit quatre *par hôte*.

**Pourquoi c'est le premier item.** C'est le plus gros écart perçu avec AWX et il ne coûte
rien au razor : le `PLAY RECAP` est dans le log, le log est le passé, et l'archivage est du
produit pur. Zéro état sur le chemin d'un job.

**À faire.**
- Parser le bloc `PLAY RECAP` en fin de capture, dans le watcher d'archivage.
- Le stocker à côté de la ligne d'archive, pas dedans : une table fille
  `run_host_result(run_id, host, ok, changed, unreachable, failed, skipped, rescued,
  ignored)`.
- L'afficher sur la page d'un run comme un tableau au-dessus du log.
- Ne **pas** en dériver l'issue globale : elle vient du code de sortie du pod, comme
  aujourd'hui. Le recap informe, il ne décide pas.

**Le piège.** Le parsing doit rester idempotent avec la re-livraison
(`TestARedeliveryProducesTheSameRow`) : les lignes filles doivent s'upserter sur
`(run_id, host)`, sinon une re-livraison double le tableau.

**Le test à écrire.** `TestARecapThatDidNotPrintLeavesNoRow` — un playbook tué par
`activeDeadlineSeconds` n'imprime pas de recap, et l'absence doit rendre « — », jamais des
zéros. C'est la même règle que l'overview : *une valeur qui ne peut pas être calculée n'est
jamais rendue comme un nombre*.

---

## 2. La machine credential n'est câblée à rien

**Le constat.** `grep -rn "ANSIBLE_PRIVATE_KEY_FILE\|--private-key\|ansible_ssh\|remote_user"
internal/ catalog/` → aucun résultat. Le type `CredentialMachineSSH` existe
(`library.go:85`), le formulaire collecte `username`, `ssh-privatekey`, `known_hosts`
(`library.go:305`) plus `passphrase` et `become-password` en optionnels
(`library.go:318`) — et rien ne relie ça au pod.

L'auteur doit deviner qu'il faut : ajouter un `SecretRef` en mode `file`, choisir un
`MountPath`, puis poser `ANSIBLE_PRIVATE_KEY_FILE` et `ANSIBLE_REMOTE_USER` à la main dans
`Env`.

C'est exactement le scénario que `machine_credential_test.go` annonce vouloir empêcher :

> « un credential qui s'enregistre, se valide, et échoue ensuite au premier run avec une
> erreur d'authentification que personne ne rattache au formulaire »

Les tests gardent la *forme* du credential. Personne ne garde son *arrivée* dans le pod.

### 2a. `known_hosts` est structurellement inutilisable

Le descripteur pose `ANSIBLE_HOST_KEY_CHECKING=True` et
`ANSIBLE_SSH_ARGS="-o ControlMaster=no -o BatchMode=yes"`. Pour qu'Ansible lise un
`known_hosts` monté, il faut `-o UserKnownHostsFile=<chemin>` — donc redéfinir
`ANSIBLE_SSH_ARGS` depuis la définition. Or `TestASecretTakingARuntimeVariableWouldEmitADuplicate`
(`internal/krow/emit/envunique_test.go`) fait échouer précisément ça, et à raison :
l'apiserver refuse un `env` dupliqué.

Le commentaire du descripteur dit *« échouer sauf si un known_hosts est fourni, ce qu'un
credential git-ssh porte déjà »*. Vrai pour git — le script de clone contrôle son propre
`GIT_SSH_COMMAND`. Faux pour un playbook.

**Conséquence concrète** : premier run contre l'inventaire → `Host key verification failed`
sur tous les hôtes, sans aucune issue depuis l'UI.

### 2b. La passphrase est collectée et perdue

`OptionalKeys()` offre `passphrase` avec ce commentaire :

> « ssh-agent n'est pas disponible dans un pod de job — donc la passphrase doit voyager
> avec la clé ou la clé est inutilisable »

Voyager avec la clé ne suffit pas : `ansible-playbook` n'a pas d'option pour fournir une
passphrase de clé, et OpenSSH ne la lit hors-terminal que via `ssh-agent` ou
`SSH_ASKPASS` + `SSH_ASKPASS_REQUIRE=force`. En l'état, le champ est saisi puis ignoré —
la variante silencieuse du bug que `TestTheFormAndTheCollectorAgree` a déjà attrapé une
fois.

**À faire.**
- Le runtime descripteur déclare comment une machine credential se câble : de quoi une
  variante de `inventoryArgs` pour l'identité — chemin de clé, user, known_hosts — rendue
  par l'émetteur. Ne pas coder « Ansible » dans l'émetteur (voir §9).
- Monter la clé à un chemin **fixe et documenté**, comme `InventoryMountDir` : l'auteur ne
  choisit pas un `MountPath`, il choisit un credential.
- `known_hosts` : soit le descripteur compose `ANSIBLE_SSH_ARGS` lui-même à partir d'une
  base + des contributions, soit on passe par `ANSIBLE_SSH_COMMON_ARGS`, qu'aucun
  descripteur ne définit et qui est donc libre. La seconde option est la moins invasive.
- Passphrase : soit `SSH_ASKPASS` avec un helper, soit **retirer le champ** et le dire dans
  le formulaire. Un champ mort est pire qu'un champ absent.

**Les tests à écrire.**
- `TestAMachineCredentialReachesThePod` — la clé, l'utilisateur et known_hosts apparaissent
  dans le manifeste émis, par valeur.
- `TestHostKeyCheckingHasSomethingToCheckAgainst` — si `ANSIBLE_HOST_KEY_CHECKING=True`,
  alors le manifeste porte un chemin `known_hosts` exploitable, ou l'émission est refusée
  avec un message nommant le credential.
- Un golden `ansible-machine-credential.yaml`.

---

## 3. Pas d'`ansible-vault`

Quatre types de credential, aucun `vault-password`. Une bonne moitié des dépôts de
playbooks réels ont des `group_vars` chiffrés. Sans `--vault-password-file`, ces dépôts ne
tournent pas — pas « tournent mal », ne tournent pas.

C'est le trou le moins cher à combler et le plus visible depuis AWX, où c'est un type de
credential de première classe.

**À faire.**
- `CredentialVaultPassword`, une seule clé `vault-password`. Widening du CHECK SQL → une
  migration `-- krow:rebuild-table` sur le modèle de `schema/krow/0005_machine_credential.sql`.
- Projeté en fichier, mode 0400, à un chemin fixe.
- `--vault-password-file` contribué par le descripteur, pas par l'émetteur (§9).
- Multi-vault (`--vault-id label@fichier`) : possible plus tard, la clé du credential
  portant le label. Ne pas le faire au premier jet.

---

## 4. Ni `--limit`, ni `--tags`, ni `--check`

`parameters.style: args` ne rend que `--extra-vars={"n": v}`
(`catalog/ansible-2.21.yaml`). Or « rejoue ce playbook sur ces trois hôtes, en check
mode » est *le* geste opérationnel d'Ansible, et AWX l'expose en prompt-on-launch sur
chaque job template.

Aujourd'hui il faut écraser `Command`/`Args` — donc perdre `inventoryArgs` et le rendu des
paramètres. C'est-à-dire : perdre l'inventaire pour pouvoir le limiter.

**À faire** — voir §9, c'est le même mécanisme. Trois besoins :
- des drapeaux booléens contribués à l'argv (`--check`, `--diff`) ;
- des drapeaux à valeur (`--limit`, `--tags`, `--skip-tags`) ;
- la distinction **figé dans la définition** (donc dans le CronJob et dans le spec hash) vs
  **demandé au lancement** (donc uniquement sur un run à la demande). C'est le
  prompt-on-launch d'AWX, et c'est la brique qui manque le plus.

**Attention au spec hash.** Une valeur demandée au lancement ne doit *pas* entrer dans le
hash — même raison que les adresses résolues de l'inventaire
(`internal/krow/model/inventory.go`) : sinon un run à la demande fait lire la définition
comme dérivée.

---

## 5. Galaxy : la reproductibilité s'arrête à l'image

Contradiction interne à corriger avant le chantier supply chain.

L'image est pinnée par digest, invariant testé — et à chaque run un init container fait :

```
ansible-galaxy collection install --force -p /collections <ce que l'utilisateur a tapé>
```

Sans version imposée, sans `cacheDir` (le descripteur l'assume : *« installer, c'est
télécharger »*). Donc :

- le contenu réel du run est décidé à chaque exécution par galaxy.ansible.com ;
- pour un cron de cinq minutes, le téléchargement domine le temps d'exécution ;
- **SBOM / provenance / cosign sont les prochains sur la roadmap** — on s'apprête à signer
  une image dont le contenu effectif n'est pas dans l'image.

AWX a résolu exactement ça avec les Execution Environments : on construit une fois, on
pousse, on pinne le digest.

**Minimum vital, avant la signature.**
- Exiger un pin à la saisie : `namespace.collection:==1.2.3`. Le formulaire refuse une
  déclaration non pinnée, comme il refuse une revendication de cache sur un runtime sans
  `cacheDir`.
- **Enregistrer les versions résolues dans l'archive.** Sans ça, « quel code a tourné le
  12 mars » n'a pas de réponse, ce qui est le point entier d'un archive d'exécution.

**Note réseau, à traiter ensemble.** Déclarer un package ouvre TCP 443 vers toute adresse
publique (`internal/krow/emit/emit.go:1048`). C'est le rectangle le plus large du modèle
réseau, et il est ouvert par une case du formulaire de dépendances. Un pin de version rend
envisageable de restreindre à l'hôte de l'index.

---

## 6. CRD avant GitLab

krow n'a pas d'API JSON, et le rejet du SPA (31/07) est bien argumenté — il tient.

Mais il élimine au passage la collection `awx.awx`, c'est-à-dire la façon dont les
boutiques AWX matures opèrent : job templates en code, revus en PR, appliqués par un
pipeline. C'est un mode de travail, pas une intégration exotique.

La réponse de krow est meilleure que REST et elle est **déjà à moitié écrite** : le modèle
est stdlib-only exactement pour ça. Un `Definition` en CRD, c'est GitOps natif — Argo CD
applique, krow compile, Kubernetes exécute. C'est le seul endroit où krow devient une
catégorie plutôt qu'un AWX plus petit.

Un deuxième forge est un travail connu que n'importe qui peut faire. Il ne différencie
rien.

**Recommandation : inverser l'ordre.** CRD, puis GitLab.

---

## 7. Ce qu'AWX fait et que krow ne fera pas — à écrire

Trois non-objectifs. Déclarés, ce sont des forces. Découverts, ce sont des déceptions.

### L'inventaire dynamique — un conflit d'architecture, pas une feature manquante

L'inventaire de krow est un fichier INI collé, 64 Ko, dans un ConfigMap. AWX a des
inventory sources (EC2, Azure, vSphere, Satellite), des group_vars, des smart inventories,
du fact caching.

Le point dur : `applier.go:390` résout les hôtes **au moment de l'apply** pour construire
la NetworkPolicy. Un inventory plugin calcule sa liste **dans le pod, au runtime**. Les
deux sont incompatibles par construction — le plugin ne pourrait pas joindre l'API cloud,
et le SSH ne s'ouvrirait vers aucun hôte découvert.

On ne peut donc pas « ajouter » l'inventaire dynamique : il faut choisir entre lui et la
NetworkPolicy étroite. C'est la première question de quiconque gère plus de cinquante
machines. **Trancher explicitement dans le README.**

### Le receptor mesh

AWX existe sous cette forme parce que les réseaux d'exploitation sont segmentés : DMZ,
sites distants, rebonds. krow ne joint que ce que le cluster joint. Kubernetes ne répond
pas à « lance ce playbook depuis le bastion du site B ».

Non-objectif défendable — mais il exclut une part réelle du marché AWX.

### Les workflows

Le refus est correct : un DAG avec nœuds d'approbation, c'est de l'état sur le chemin
d'exécution, exactement ce que le razor interdit. Mais c'est **la raison n°1 pour laquelle
une boutique AWX ne peut pas partir**. Renvoyer explicitement vers Argo Workflows plutôt
que laisser chercher.

---

## 8. SSO

Pas de SAML, pas d'OIDC, pas de LDAP. Toute organisation assez grande pour faire tourner
AWX a un IdP et une politique qui interdit les comptes locaux.

Ce n'est pas une question de razor : c'est une condition d'entrée.

Le modèle de rôles lui-même est bon — quatre rôles globaux plus appartenance à une
organisation (`internal/krow/model/identity.go`), contre le RBAC par objet d'AWX
(admin/execute/read/use, par job template, par inventaire, par credential). Plus simple, et
probablement mieux. L'absence d'IdP est bloquante indépendamment de ça.

OIDC seul suffit au premier jet. SAML si un client le demande, jamais avant.

---

## 9. La tension à trancher maintenant : le descripteur devient Ansible-shaped

La règle du repo dit :

> « Si l'émetteur devait savoir quel runtime il rend, c'est qu'un champ manque au schéma
> du descripteur. »

`InventoryArgs` est ce champ — ajouté pour un runtime. C'est le bon échappatoire. Mais les
§2, §3 et §4 ci-dessus vont chacun réclamer le même traitement : le câblage d'identité, le
`--vault-password-file`, `--limit`, `--tags`, `--check`. Quatre champs Ansible-shaped de
plus, et le schéma de descripteur est un schéma Ansible que les autres runtimes tolèrent.

**Trancher la forme générique avant d'écrire le quatrième.** La piste : des *contributions
d'argv* déclarées par le descripteur — un nom, un template, une source (constante,
credential, inventaire, paramètre de lancement), et un drapeau « demandable au lancement ».
`inventoryArgs` en devient un cas particulier plutôt qu'un champ dédié, et le
prompt-on-launch d'AWX tombe gratuitement pour tous les runtimes.

Faire ça d'abord fait de §2, §3 et §4 des fichiers YAML au lieu de trois modifications de
l'émetteur. C'est le test de la règle, appliqué au moment où il compte.

---

## Ordre d'exécution proposé

1. **§9** — le mécanisme de contributions d'argv. Tout le reste en dépend.
2. **§2** — machine credential de bout en bout. Sans ça, Ansible ne tourne pas.
3. **§3** — vault-password.
4. **§4** — `--limit` / `--tags` / `--check` + prompt-on-launch.
5. **§1** — PLAY RECAP par hôte.
6. **§5** — pin Galaxy + versions archivées. **Avant** SBOM/cosign.
7. **§7** — non-objectifs dans le README. À faire n'importe quand, coûte une heure.
8. **§6** — CRD, avant GitLab.
9. **§8** — OIDC.

§1 peut se faire en parallèle de tout : il ne touche que le watcher et l'archive.

---

## Ce qui n'est pas dans cette liste, et pourquoi

- **Postgres / Redis** — déjà arbitré dans docs/DESIGN.md, déclencheur `replicas: 2`, rien à
  ajouter.
- **Le SPA** — arbitré le 31/07, le raisonnement tient.
- **Job slicing, instance groups, callbacks de provisioning** — c'est de l'ordonnancement.
  Kubernetes ou rien.
- **Le fact caching** — c'est de l'état persistant sur le chemin d'un job. Le razor le
  refuse, et Ansible sait le mettre ailleurs (`redis`, `jsonfile` sur un volume) si
  quelqu'un le veut vraiment. Ce serait un champ de descripteur, pas une fonctionnalité de
  krow.
