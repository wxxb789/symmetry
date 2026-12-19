module non_typechecking_mutant {
  var x: int

  action init: bool = x' = 0

  // mutant:type-error
  action step: bool = all {
    x' = x + 1,
  }

  invariant Safety = x >= 0
}
