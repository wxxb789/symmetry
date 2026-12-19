module anchorless_invariant {
  var x: int

  action init: bool = x' = 0
  action step: bool = x' = x

  invariant Safety = x == 0
}
