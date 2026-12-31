defmodule SymmetryControl.Execution.RunEndSessionOutcomeTest do
  use SymmetryControl.DataCase

  alias SymmetryControl.Fixtures.Archive

  setup do
    World.freeze!()
    repository = then(Fixtures.project(), &{&1, Fixtures.repository(&1)})
    {project_id, repository_id} = repository
    world = World.new(project_id: project_id)
    %{world: world, repository: row!("repositories", id: repository_id).full_name}
  end

  # A collected session of the run, with a client-supplied outcome that must not count.
  defp collect!(world, run, repository, content \\ "work") do
    native = Fixtures.unique("native")

    body =
      Archive.body(world.instance, repository, [
        %{
          "native_session_id" => native,
          "origin" => "symmetry_run",
          "run_id" => run.run_id,
          "outcome" => "succeeded",
          "turns" => [Archive.turn(1, content)]
        }
      ])

    Archive.ingest!(world.instance, body)
    native
  end

  defp outcome(native), do: row!("collected_sessions", native_session_id: native).outcome

  for {state, expected} <- [{"succeeded", "succeeded"}, {"failed", "failed"}, {"stopped", nil}] do
    test "a #{state} settlement leaves the collected session outcome #{inspect(expected)}", %{
      world: world,
      repository: repository
    } do
      run = World.run!(world)
      native = collect!(world, run, repository)
      assert outcome(native) == nil

      {:ok, _} = World.settle(run, unquote(state))
      assert outcome(native) == unquote(expected)
    end
  end

  test "an expiry propagates failed", %{world: world, repository: repository} do
    run = World.run!(world)
    native = collect!(world, run, repository)
    World.expire!(run)
    assert outcome(native) == "failed"
  end

  test "forfeiture and switch stop never write an outcome", %{world: world, repository: repository} do
    switched = World.run!(world)
    native = collect!(world, switched, repository)

    switch_id = World.initiate_switch!(world, switched)
    {:ok, _} = World.switch_stop(world, switched, switch_id)

    reader = World.run!(world, access: :readonly, agent: "opencode")
    forfeited = collect!(world, reader, repository)
    :ok = World.revoke(world)

    assert {outcome(native), outcome(forfeited)} == {nil, nil}
  end
end
