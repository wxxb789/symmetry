module witness_ok {
  var x: int

  action init: bool = x' = 0
  action step: bool = x' = x + 1

  val Target: bool = x == 2
}
