module deadlock_mutant {
  var x: int

  action init: bool = x' = 0

  // mutant:deadlock
  action step: bool = any {
    all { x == 0, x' = 1 },
    all { x > 0, x' = x },
  }

  invariant Safety = x <= 1
}
