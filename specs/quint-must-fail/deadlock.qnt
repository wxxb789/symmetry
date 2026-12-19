module deadlock {
  var x: int

  action init: bool = x' = 0
  action step: bool = all { x < 0, x' = x }

  invariant Safety = x >= 0
}
