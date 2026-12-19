module witness {
  var x: int
  var lastCode: str

  action init_w: bool = all { x' = 0, lastCode' = "init" }
  action step_w: bool = all { x' = x, lastCode' = lastCode }

  val Witness: bool = lastCode == "witness"
}
