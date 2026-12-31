defmodule SymmetryControl.Concurrency.TaskNumberingTest do
  use SymmetryControl.ConcurrencyCase

  test "concurrent task creation in one project numbers 1 and 2" do
    project_id = Fixtures.project()
    user = Fixtures.user()
    create = fn -> Fixtures.task(project_id, user).task.number end

    holder = hold!(create)
    second = Task.async(create)
    wait_blocked_on!(holder)

    assert [release!(holder), Task.await(second)] == [1, 2]
  end
end
