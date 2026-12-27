module failing_test {
  var x: int

  action init: bool = x' = 0
  action step: bool = x' = x

  run passingTest = init.then(all {
    step,
    assert(x == 0),
  })

  run failingTest = init.then(all {
    step,
    assert(x == 1),
  })
}
