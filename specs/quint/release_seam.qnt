module release_seam {
  // Launch keys represent two complete, distinct fence/receipt identities of one run.
  pure val Launches: Set[int] = Set(1, 2)
  pure val Routes: Set[str] = Set("switch", "release")
  pure val None: int = 0

  type Control = { owner: int, stops: int -> str, target: int, lockVersion: int }
  type Replay = { expected: bool, replayed: bool, before: Control }
  type State = {
    control: Control,
    localOwner: int,
    live: Set[int],
    journal: int -> str,
    requests: Set[(int, str)],
    acks: Set[int],
    requestDrop: bool,
    ackDrop: bool,
    daemonRestart: bool,
    controlRestart: bool,
    replay: Replay,
  }

  pure val EmptySlots: int -> str = Map(1 -> "none", 2 -> "none")
  pure val Free: Control = { owner: None, stops: EmptySlots, target: None, lockVersion: 0 }
  pure def noReplay(c: Control): Replay = { expected: false, replayed: false, before: c }
  var s: State

  action init = s' = {
    control: Free,
    localOwner: None,
    live: Set(),
    journal: EmptySlots,
    requests: Set(),
    acks: Set(),
    requestDrop: true,
    ackDrop: true,
    daemonRestart: true,
    controlRestart: true,
    replay: noReplay(Free),
  }

  pure def firstRoute(key: int): str = if (key == 1) "switch" else "release"
  pure def stopped(c: Control, key: int): bool = c.stops.get(key) != "none"
  pure def physicalPause(target: int, stops: int -> str): bool =
    if (target == None) false else stops.get(target) == "none"

  // Both authenticated routes use the same canonical proof identity. The two paths
  // can replay one another, including after the mutable claim belongs to a successor.
  pure def replayAvailable(requestRoute: str, factRoute: str): bool =
    Routes.contains(requestRoute) and Routes.contains(factRoute)

  action grant(key: int): bool = {
    val c = s.control.with("owner", key).with("lockVersion", s.control.lockVersion + 1)
    all {
      s.control.owner == None,
      not(stopped(s.control, key)),
      key == 1 or stopped(s.control, 1),
      s' = s.with("control", c).with("replay", noReplay(c)),
    }
  }

  action start(key: int): bool = all {
    s.control.owner == key,
    s.localOwner == None,
    s' = s.with("localOwner", key).with("live", s.live.union(Set(key))),
  }

  action journalStop(key: int): bool = all {
    s.localOwner == key,
    s.live.contains(key),
    s' = s.with("live", s.live.exclude(Set(key))).with("journal", s.journal.put(key, "proof")),
  }

  action markReady(key: int): bool = all {
    s.journal.get(key) == "proof",
    s' = s.with("journal", s.journal.put(key, "ready")),
  }

  action pause = {
    val target = if (physicalPause(s.control.target, s.control.stops)) s.control.target else s.control.owner
    val c = s.control.with("target", target)
    s' = s.with("control", c).with("replay", noReplay(c))
  }

  action send(key: int, route: str): bool = all {
    s.journal.get(key) == "ready",
    route == "release" or (key == 1 and route == "switch"),
    not(s.requests.contains((key, route))),
    s' = s.with("requests", s.requests.union(Set((key, route)))),
  }

  action deliver(key: int, route: str): bool = {
    val fact = s.control.stops.get(key)
    val replayed = replayAvailable(route, fact)
    val first = fact == "none" and s.control.owner == key and route == firstRoute(key)
    val c = if (first)
      s.control.with("owner", None).with("stops", s.control.stops.put(key, route))
        .with("lockVersion", s.control.lockVersion + 1)
      else s.control
    val acks = if (first or replayed) s.acks.union(Set(key)) else s.acks
    val observed = { expected: fact != "none", replayed: replayed, before: s.control }
    all {
      s.requests.contains((key, route)),
      s' = s.with("control", c).with("requests", s.requests.exclude(Set((key, route))))
        .with("acks", acks).with("replay", observed),
    }
  }

  action settleAck(key: int): bool = {
    val matches = s.localOwner == key and s.journal.get(key) == "ready"
    val local = if (matches) None else s.localOwner
    val journal = if (matches) s.journal.put(key, "acked") else s.journal
    all {
      s.acks.contains(key),
      s' = s.with("localOwner", local).with("journal", journal).with("acks", s.acks.exclude(Set(key))),
    }
  }

  action dropRequest(key: int, route: str): bool = all {
    s.requestDrop,
    s.requests.contains((key, route)),
    s' = s.with("requests", s.requests.exclude(Set((key, route)))).with("requestDrop", false),
  }

  action dropAck(key: int): bool = all {
    s.ackDrop,
    s.acks.contains(key),
    s' = s.with("acks", s.acks.exclude(Set(key))).with("ackDrop", false),
  }

  action restartDaemon = all {
    s.daemonRestart,
    s' = s.with("requests", Set()).with("acks", Set()).with("daemonRestart", false),
  }

  action restartControl = all {
    s.controlRestart,
    s' = s.with("acks", Set()).with("replay", noReplay(s.control)).with("controlRestart", false),
  }

  action step = {
    nondet key = Launches.oneOf()
    nondet route = Routes.oneOf()
    any {
      grant(key), start(key), journalStop(key), markReady(key), pause,
      send(key, route), deliver(key, route), settleAck(key), dropRequest(key, route), dropAck(key),
      restartDaemon, restartControl, s' = s,
    }
  }

  val InvPhysicalExclusion = s.live.size() <= 1 and s.live.forall(key => s.localOwner == key)
  val InvStoppedHasNoControlClaim = Launches.forall(key => stopped(s.control, key) implies s.control.owner != key)
  val InvExactAck = Launches.forall(key =>
    (Set("proof", "ready").contains(s.journal.get(key)) implies s.localOwner == key) and
    (s.journal.get(key) == "acked" implies (s.localOwner != key and stopped(s.control, key))))
  val InvExactReplay = s.replay.expected implies (s.replay.replayed and s.control == s.replay.before)

  def released(key: int): bool = s.control.owner != key and s.localOwner != key and
    (s.control.target != key or not(physicalPause(s.control.target, s.control.stops)))

  // Fairness is per launch and action, not for the disjunction of all steps. A
  // continuously available delivery must progress once the bounded faults are spent.
  temporal fairDelivery =
    weakFair(send(1, "switch"), s) and weakFair(deliver(1, "switch"), s) and
    weakFair(send(1, "release"), s) and weakFair(deliver(1, "release"), s) and weakFair(settleAck(1), s) and
    weakFair(send(2, "release"), s) and weakFair(deliver(2, "release"), s) and weakFair(settleAck(2), s)

  temporal EventuallyClearsAcceptedStops = fairDelivery implies (
    (stopped(s.control, 1) leadsTo released(1)) and (stopped(s.control, 2) leadsTo released(2)))

  temporal EventuallyAcknowledgesReadyJournal = fairDelivery implies (
    ((s.journal.get(1) == "ready") leadsTo (s.journal.get(1) == "acked")) and
    ((s.journal.get(2) == "ready") leadsTo (s.journal.get(2) == "acked")))

  run pauseBeforeStopAndSuccessorPauseTest = init
    .then(grant(1)).then(start(1)).then(pause)
    .expect(s.control.target == 1 and physicalPause(s.control.target, s.control.stops))
    .then(journalStop(1)).then(markReady(1)).then(send(1, "switch")).then(deliver(1, "switch"))
    .expect(s.localOwner == 1 and s.control.owner == None and not(physicalPause(s.control.target, s.control.stops)))
    .then(settleAck(1)).then(grant(2)).then(start(2)).then(pause)
    .expect(stopped(s.control, 1) and s.control.target == 2 and physicalPause(s.control.target, s.control.stops))

  run pauseAfterStopTest = init
    .then(grant(1)).then(start(1)).then(journalStop(1)).then(markReady(1))
    .then(send(1, "switch")).then(deliver(1, "switch")).then(pause)
    .expect(s.control.target == None and not(physicalPause(s.control.target, s.control.stops)))

  run lostAckRestartAndReorderedReplayTest = init
    .then(grant(1)).then(start(1)).then(journalStop(1)).then(markReady(1))
    .then(send(1, "switch")).then(dropRequest(1, "switch"))
    .then(send(1, "switch")).then(deliver(1, "switch")).then(dropAck(1))
    .then(restartControl).then(restartDaemon)
    .then(grant(2)).then(send(1, "release")).then(deliver(1, "release"))
    .expect(s.control.owner == 2 and s.localOwner == 1 and s.replay.replayed)
    .then(send(1, "release")).then(settleAck(1)).then(start(2)).then(journalStop(2)).then(markReady(2))
    .then(send(2, "release")).then(deliver(2, "release")).then(deliver(1, "release"))
    .expect(s.replay.replayed and s.control.stops == Map(1 -> "switch", 2 -> "release") and s.localOwner == 2)
    .then(settleAck(1)).expect(s.localOwner == 2 and s.journal.get(2) == "ready")
    .then(settleAck(2)).expect(s.localOwner == None and s.journal.get(2) == "acked")
}
