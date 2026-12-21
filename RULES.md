# Tank Tactics — Prototype Rules, Version 2

## 1. Scope and authority

This document defines an asynchronous, server-authoritative game for friends. It combines the original talk's daily action points, transfers, and jury with a proposed fog-of-war variant. It is not a transcription of an official or canonical ruleset.

Sources:

- [Ludii adaptation](https://ludii.games/details.php?keyword=Tank%20Tactics).
- [Talk transcript](transcript.txt), especially the explanations around 4:19–7:20.
- Alliance game accounts: [Part 1](transcripts/troll1.txt), [Part 2](transcripts/troll2.txt), [Part 3](transcripts/troll3.txt).

The sources leave details unspecified and differ on daily versus turn-based play. Every rule below is normative for this prototype. In particular, board size, distance, upgrade cost, visibility, timing, resignations, and concurrency rules are explicit design choices. If a source conflicts with this document, this document governs this version.

The server knows the full state. Privacy means information is withheld from other players and ordinary game-admin interfaces; it does not mean cryptographic protection against the server operator. Logical deductions, voluntary disclosures, and collusion cannot be prevented.

## 2. Objective and participants

- A match starts with 2–32 players, limited to one player per board cell.
- Each player controls exactly one named tank. The association between player and tank is public and remains fixed.
- The last living tank wins. There are no team victories or shared victories.
- A player whose tank is eliminated cannot return to play or perform further tank actions, but can vote once eligible for the jury.
- Spectators can see only public information and cannot act or vote.
- A person should control only one player account in a match. Enforcing real-world identity is outside these rules.

## 3. Match lifecycle and setup

### 3.1 Lobby

The host creates a lobby and invites players. Players can join or leave before the match starts. No game actions, jury votes, or daily income occur in the lobby.

Each player receives a default icon and color. In the lobby, players may change their own icon, upload a picture, and customize their marker color. Appearances are public within the match, may be duplicated, and lock when the match starts. They never affect gameplay.

To start, the host fixes the roster and starts the match immediately. The start instant is the server time at which this atomic operation takes effect; scheduling a future start is not part of this version. Players cannot join afterward, and rules cannot be changed during the match.

### 3.2 Board

The host chooses a square board of side S when starting the match, from 5 to 30 cells. The lobby recommends the nearest integer to 15 × √(N / 14), using at least two players for N. This approximates the recorded game's density of 14 players on 225 cells. The host may override the recommendation. A draft size does not restrict joining. If the board cannot fit the current roster, start fails without locking either setting or assigning positions.

Cells have integer coordinates (x, y), with 0 <= x < S and 0 <= y < S. The origin is the upper-left cell; x increases rightward and y increases downward.

The board has no terrain, obstacles, wrapping edges, or elevation. Every cell is traversable. At most one living tank occupies a cell.

The server selects a uniformly random assignment of the starting tanks to distinct board cells. The resulting starting positions are public. No minimum separation is enforced, and no player chooses their initial position.

### 3.3 Initial tank state

Every tank starts with:

| Attribute | Initial value |
| --- | --- |
| Health | 3 |
| Action points (AP) | 0 |
| Shooting/transfer range | 3 |
| Status | Living |

Day 0 is a preparation period. Players can see positions and negotiate, but cannot afford movement, attacks, transfers or upgrades until the first active payout. Resignation remains available.

### 3.4 Match states

A match is in exactly one state: lobby, active, paused, finished, or cancelled.

- Only active matches accept gameplay actions or jury votes.
- The host may pause an active match and resume a paused match. Both are public events.
- Pausing does not stop the clock or shift the daily schedule. Any boundary that occurs while paused is skipped: no AP are granted and the open jury ballot stays open. Resuming grants no AP and does not close the ballot.
- The host may cancel a lobby, active match, or paused match. Cancellation is public and has no winner.
- Finished and cancelled matches are immutable. They cannot be resumed.
- After starting, the host cannot remove players, change resources, move tanks, reverse actions, or inspect secrets through the ordinary game-admin interface. Players leave through resignation instead.

## 4. Time, income, and action ordering

### 4.1 Game days

There are no player turns. Living players can act whenever the match is active and they can afford a legal action.

The host chooses a daily UTC rollover time when starting the match (default 22:00). Day 1 starts at the first occurrence strictly after match start, even if the match starts exactly at the chosen time. Later days start every 24 hours, including while paused. The server clock is authoritative. Existing matches without a configured rollover retain their original schedule.

AP accumulate without a gameplay cap, expire only on elimination or match termination, and cannot be borrowed. All AP amounts are nonnegative integers. Implementations must not allow arithmetic overflow; they must use exact integer arithmetic with sufficient capacity.

### 4.2 Boundary processing

Before processing a new request at or after a daily boundary, the server accounts for every elapsed boundary in chronological order. If the match was paused at a boundary, the day advances, but the boundary grants no AP and does not close, replace, or change eligibility for the open ballot. Skipped grants are never made up. If the match was active at a boundary, apply one atomic transition:

1. Close the open jury ballot, even if it began more than one day earlier.
2. Give each living tank 1 bonus AP per complete group of three jury votes.
3. Give every living tank 1 daily AP.
4. Open the new day's ballot with a fresh set of eligible jurors and no selections.

No tank receives more than one normal daily AP for the same day. Jury awards are additional. Offline players receive income normally at active boundaries. No boundaries are processed after the match ends.

A boundary is processed before any new request at that instant, including pause and resume. Thus a pause at the exact boundary takes effect after that boundary's grants, and a resume at the exact boundary does not recover the skipped grants. A request waiting in a network queue does not reserve the old day's board state, AP balance, or ballot.

### 4.3 Serialized actions

The server processes all accepted state changes in a single total order. Each action observes the result of earlier changes, not a client's possibly stale view.

For example, if two shots would eliminate the same tank, the first ordered lethal shot eliminates it. A later shot at that eliminated tank fails and costs nothing. If a tank moves before a queued shot is processed, range is checked against its new position.

Every gameplay request carries an identifier unique to that player and match. Retrying the same identifier and identical payload returns the original result without repeating its effects. Reusing the identifier with a different payload is rejected. This applies to failed requests too; a new attempt requires a new identifier.

After authentication, resolve an already-recorded request identifier before checking current match status or revalidating its action. Thus a retry can retrieve its original result even after elimination or match termination. New requests are subject to the current match state. Vote submissions, replacements, and withdrawals follow the same ordering and retry rules; a retried vote never changes a later ballot.

The server determines the processing order; the game does not promise simultaneous actions, latency compensation, or equal network latency.

## 5. Geometry

Distance is Manhattan distance:

    distance(a, b) = abs(a.x - b.x) + abs(a.y - b.y)

Consequently:

- Only the four orthogonally neighboring cells are adjacent (up, down, left, and right).
- A diagonal move is not a single action. Reaching a diagonally neighboring cell requires two legal orthogonal moves, costing 2 AP in total.
- A target at distance equal to range is in range.
- Range forms a diamond around the acting tank, clipped to the board.
- Tanks do not block movement between adjacent cells, shots, or transfers. Only the destination cell's occupancy matters for movement.
- There is no line-of-sight or pathfinding test for shots or transfers; their distance depends only on the two endpoint coordinates. Movement still requires each individual destination cell to be unoccupied.

## 6. Actions

The following is the complete set of living-player gameplay actions. A successful action takes effect immediately in server processing order. An invalid action changes no gameplay state and spends no AP. No action may target an account outside the match.

Except for resignation, the acting tank must be living and have the listed AP available. Eliminated players cannot perform any action in this section.

### 6.1 Move

- Cost: 1 AP.
- Choose one adjacent, in-bounds cell not occupied by a living tank.
- Deduct 1 AP and move to that cell atomically.
- Moving to the current cell, off the board, or more than one cell away is invalid.
- Movement is public, including tank identity and old/new positions. No AP balance is disclosed.

### 6.2 Shoot

- Cost: 1 AP.
- Choose another living tank within the acting tank's current range.
- Deduct 1 AP and reduce the target's health by exactly 1 atomically.
- Self-targeting is invalid.
- Shots always hit. There is no accuracy roll, armor, retaliation, cooldown, projectile travel time, or extra damage.
- If health becomes 0, apply elimination immediately as part of this action.
- A nonlethal shot changes no public state. The target receives a private damage notification without attacker identity. The attacker receives a private success confirmation.
- A lethal shot publicly identifies the eliminated tank and the tank that delivered this shot. Earlier attackers are not disclosed.
- Only the target can see its remaining health, not the attacker, host or spectators.

### 6.3 Transfer one AP

- Cost to sender: exactly 1 AP, which becomes the recipient's AP; there is no additional fee.
- Choose another living tank within the sender's current range.
- Deduct 1 AP from the sender and add 1 AP to the recipient atomically.
- The recipient's range is irrelevant, and recipient approval is not required.
- Self-transfers are invalid. Transfers to eliminated tanks are invalid.
- The transfer is private to the sender and recipient. Each learns the other's identity and that exactly 1 AP was transferred, but not the other's balance.
- AP received can be spent or transferred again immediately. There are no daily transfer limits or restrictions on chains, cycles, alliances, or betrayals.
- A request transfers only one point. Sending multiple points requires multiple separately ordered actions; the intervening board state may change.

### 6.4 Upgrade range

- Cost: 2 AP.
- Deduct 2 AP and increase the acting tank's range by exactly 1.
- Maximum range is 5 on every board. Attempting to upgrade at that maximum is invalid and costs nothing.
- The upgrade and new range are private to the owner.
- An upgrade affects both shooting and transfers immediately. It never affects movement.

### 6.5 Resign

- Cost: 0 AP. No AP balance is required.
- A living player may resign while the match is active.
- Resignation immediately eliminates their tank using the rules below, with no credited attacker.
- Resignation cannot be revoked. Disconnecting or closing a browser does not resign.

There is no pass action: doing nothing saves AP. There is no healing, resurrection, AP theft, range reduction, automatic fire, or resource reward for eliminating a tank.

## 7. Elimination and victory

Elimination occurs when a shot reduces health to 0 or a living player resigns.

As one atomic transition:

1. Set the tank's status to eliminated and its health to 0.
2. Discard its remaining AP; they cannot be recovered or transferred.
3. Remove it from board occupancy. Its last position remains in public history, but the cell is immediately available.
4. Stop its future daily income and eligibility to receive transfers or jury awards.
5. Publish the elimination and its cause. For a lethal shot, name the final attacker. For resignation, name no attacker.
6. If exactly one tank remains living, finish the match and publicly declare that tank's player the winner.

The winning action completes normally before the match finishes. No additional actions, votes, or income occur afterward. On finish or cancellation, discard any open ballot without granting awards. A last surviving player cannot subsequently resign in that finished match.

Because actions are serialized and there is no self-damage, simultaneous elimination and a zero-survivor outcome are not possible under these rules.

There is no automatic inactivity elimination, time limit, tie-breaker, or stalemate resolution. If players refuse to finish, the match remains active until someone wins or the host cancels it. Being offline never grants invulnerability.

## 8. Jury

### 8.1 Eligibility

The initial ballot opens on day 0 with no jurors. Every eliminated player immediately joins the current ballot with no selection, unless the match ends. This applies equally to resignation and lethal shots. Existing votes are unaffected. All eliminated players remain eligible for subsequent ballots.

### 8.2 Voting

- Each eligible juror has one vote per ballot and may select any currently living tank, regardless of position or range.
- While the match is active, a juror may submit, replace, or withdraw their selection for the open ballot. Vote requests identify the ballot by the game day it opened, which may differ from the current game day. The server rejects requests for any ballot other than the one currently open.
- Only the final accepted selection counts. Having no selection means abstaining. If the selected tank is eliminated before the ballot closes, the selection yields no award unless the juror replaces it with a living target before the deadline.
- Voting costs no AP. Votes cannot be transferred, accumulated, or cast on behalf of another account.

### 8.3 Awards and visibility

- At ballot close, each still-living tank receives 1 bonus AP for every complete group of three distinct votes. Multiple tanks may qualify. Remainders are discarded.
- The bonus is available immediately after the boundary, along with normal daily income. Selections never carry over.
- Every juror eligible for the current ballot can see the identity and current selection of every eligible juror, including who has no selection. Accepted submissions, replacements, and withdrawals are reflected in this view without waiting for the ballot to close.
- The current ballot remains visible to eligible jurors while paused. Existing selections survive skipped boundaries, and eligible jurors can change them again after resumption. Skipped boundaries do not close a ballot or add activity entries.
- Only current jurors may see jury history during an active or paused match, including ballots from before they joined. Each closed ballot with jurors records the opening and closing days, eligible jurors, final selections (including abstentions and eliminated targets), and actual awards. Intermediate changes, discarded ballots and ballots without jurors are not recorded. No ballot history is shown after the match ends.
- Jury activity groups each ballot's selections by recipient and lists the jurors who voted for them. Abstentions are omitted. A target eliminated before close is marked as eliminated and receives no award. Later eliminations do not change earlier results.
- Each recipient is privately notified of the total bonus AP, without vote counts or voter identities. No public event announces any vote, tally, or award.

## 9. Information and fog of war

Fog of war hides resources and action attribution, not locations. No client receives another player's hidden fields, even if its interface does not display them.

| Information | Public | Owner/participants | Server only |
| --- | --- | --- | --- |
| Roster, tank identities, board size | Yes | Yes | — |
| Living tanks' current positions | Yes | Yes | — |
| Public movements and eliminations | Yes | Yes | — |
| Match status, game day, next boundary | Yes | Yes | — |
| Final attacker for an elimination by shot | Yes | Yes | — |
| Current AP balance | No | Tank owner | Full state |
| Current health | No | Tank owner | Full state |
| Current range and upgrades | No | Tank owner | Full state |
| Nonlethal damage event | No | Target sees damage; attacker sees their own successful shot | Full attribution |
| Transfer | No | Sender and recipient see identities and amount | Full event |
| Current jury ballot | No | Eligible jurors see every eligible juror's identity and current selection or lack thereof | Full ballot state |
| Jury history | No | Current jurors see recorded final ballots and awards while active or paused | Recorded ballots and awards |
| Jury award | No | Recipient sees own award; jurors see historical awards | Tallies and awards |
| Remaining AP at elimination | No | Former owner may retain their own history | Full history |

Additional requirements:

- The owner can see their own action history, received transfers, received damage, income, and jury awards. Their damage history must not disclose nonlethal attackers.
- Owners can see their own tank state after elimination, with health and AP both 0. They retain access to the same historical secrets they were entitled to while living and can see the current jury ballot once eligible for it.
- A successful nonlethal attacker knows which target they shot, but receives no extra information about other attackers.
- An eliminated player or spectator does not gain access to all secrets.
- Match completion or cancellation does not reveal hidden history or final secret balances. Any future reveal mode would be a different rules version requiring agreement before starting.
- Outgoing notifications, reconnect snapshots, exports, and histories follow the same visibility policy.
- Do not publish a global action counter, hidden-event timestamps, or placeholder events that explicitly announce private actions. Public event numbering, if present, must count public events only.
- Public positions and known starting resources can still support deductions. For example, a successful transfer proves the sender had at least 1 AP. This is permitted information leakage through the rules, not a promise of perfect anonymity.
- Players may privately discuss, lie about, or voluntarily reveal their resources and plans. Alliances and promises are not enforced by the server.

## 10. Validation, failures, and notifications

- Authentication binds a request to its player. A request cannot nominate a different acting player.
- Validate all conditions against authoritative state at processing time. Never trust a client-supplied balance, range, health, timestamp, or action result.
- Failure spends no AP and produces no public event. Return enough information for the requester to correct their action without exposing another player's private state.
- A range failure may say that the target is outside the requester's range. It must not reveal the target's range, AP, or private actions.
- A failed shot must not be used to distinguish different positive target-health values. All living targets satisfy the same health-related validity condition.
- Persist the action and resulting notifications together, or use equivalent reliable delivery. Losing a notification must not undo or repeat an action.
- Notifications may arrive late or be duplicated by transport. Clients must reconcile against authoritative snapshots and deduplicate events they receive.
- A stale view does not entitle a player to an otherwise invalid action or a refund for an action that succeeded as specified.
- Service outages do not change the match's active or paused status. On recovery, account for elapsed boundaries using the status at each boundary. An explicit host pause takes effect only when accepted; no retroactive pauses or rollbacks are permitted.

## 11. Reference cases

These cases are normative examples; they do not add exceptions to the rules.

1. **Orthogonal movement:** A tank at (2, 2) can spend 1 AP to move to an empty (3, 2). A direct move to (3, 3) is invalid and costs nothing; reaching it requires two separate legal moves via an empty intermediate cell, costing 2 AP in total.
2. **Range boundary:** A tank at (2, 2) with range 3 can shoot a living tank at (5, 2) or (4, 3), but not one at (4, 4) or (6, 2).
3. **Asymmetric transfer:** A range-4 tank can transfer to a range-3 tank four cells away. The recipient cannot transfer back unless it moves closer or upgrades.
4. **Daisy chain:** A gives 1 AP to B; B may immediately give that point to C if C is within B's range. There is no forwarding fee.
5. **Last blow:** A and B each inflict one nonlethal hit on C, then D inflicts the third hit. Only D is publicly credited. C's prior damage notifications do not identify A or B.
6. **Concurrent AP use:** A has 1 AP and submits a move and a shot. Whichever request is processed first may succeed; the other fails for insufficient AP unless an intervening income or transfer supplies another point.
7. **Concurrent lethal shots:** C has 1 health. A's shot is processed first and eliminates C. B's later shot at C fails without spending AP. If A's shot finishes the match, B's request instead fails because the match is finished.
8. **Retry:** An accepted transfer is retried with the same request identifier and payload. The original confirmation is returned and no additional AP moves.
9. **Daily boundary:** A living tank with 0 AP and no jury award has 1 AP immediately after the first active boundary. Reconnecting or retrying does not grant another point.
10. **Jury threshold:** Three eligible jurors select A and six select B. If both tanks remain living at close, A gains 2 AP and B gains 3 AP including daily income.
11. **New juror:** C is eliminated during day 2. C can immediately vote on the open ballot. If it closes at the start of day 3, a new request targeting that ballot at the day-3 boundary is rejected.
12. **Pause:** The host pauses two hours before the day-1 boundary and resumes ten hours later. Day 1 begins on schedule during the pause, but no AP are granted and the day-0 ballot stays open. If still active at the day-2 boundary (16 hours after resuming), the match closes that ballot, grants any qualifying jury bonuses and one normal daily AP per living tank, and opens the day-2 ballot. There is no make-up AP for day 1.
13. **Resignation:** With three living tanks, A resigns and its points disappear. With two living tanks, A resigning immediately makes the other tank the winner.
14. **Private range:** Observers see A stay in place while A upgrades. They receive no upgrade event or new range. A later legal long-distance action may nevertheless imply a range increase.
15. **Jury visibility:** Eligible jurors A and B can both see that A selected C and B has no selection. If A withdraws, both see that A has no selection. Living tank owner C and spectators cannot see the ballot or history. Newly eliminated players immediately see both while the match continues.

## 12. Implementation acceptance checklist

A conforming implementation must demonstrate that:

- All actions, daily grants, jury awards, eliminations, and terminal transitions obey the ordering and atomicity rules.
- Requests cannot overspend, impersonate another player, double-claim income, duplicate transfers through retries, or act after elimination.
- Board boundaries, Manhattan distance, orthogonal-only movement, occupancy, and range caps are enforced consistently.
- Clients never receive secrets outside the visibility table, including through live updates and histories.
- Jury eligibility, vote changes, abstentions, eliminated targets, thresholds, ballot deadlines, and juror-only ballot visibility follow these rules.
- Pause/resume never shifts the schedule, awards AP or closes a ballot at a skipped boundary, or grants make-up AP. Outage recovery and reconnects preserve these rules without processing any boundary twice.
- All reference cases above pass automated tests.