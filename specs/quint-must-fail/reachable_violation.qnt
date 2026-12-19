module reachable_violation {
  var x: int

  action init: bool = x' = 0
  action step: bool = x' = x + 1

  invariant Safety = x <= 1
}
