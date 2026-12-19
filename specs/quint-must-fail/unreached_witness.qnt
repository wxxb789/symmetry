module unreached_witness {
  var x: int

  action init: bool = x' = 0
  action step: bool = x' = x

  val NeverTarget: bool = x == 1
}
