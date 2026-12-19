module surviving_mutant {
  var x: int

  action init: bool = x' = 0

  // mutant:survivor
  action step: bool = all {
    x' = if (x < 2) x + 1 else x,
  }

  invariant Safety = x >= 0
}
