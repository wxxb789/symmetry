module reachable_violation {
  var x: int
  pure val Limit: int = 2

  action init: bool = x' = 0
  action step: bool = all {
    x < Limit,
    x' = x + 1,
  }

  invariant Safety = x < 2
  invariant Bound = x <= 2
  val NeverTarget: bool = x == 3
}
