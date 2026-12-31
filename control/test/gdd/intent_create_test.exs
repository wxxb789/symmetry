defmodule SymmetryControl.Gdd.IntentCreateTest do
  use SymmetryControl.DataCase

  import SymmetryControl.Gdd.Steps

  alias SymmetryControl.Fixtures.Gdd, as: GddFixtures
  alias SymmetryControl.Gdd

  setup do: %{world: GddFixtures.world()}

  test "only the host or an instance with an active agent run may create intents", %{world: world} do
    subject = Fixtures.oid()
    attrs = GddFixtures.intent_attrs(world, "review", subject)
    peer = Fixtures.enroll(world.user)

    foreign_user = Fixtures.user()
    team_id = insert!("teams", name: "other", slug: Fixtures.unique("team"))
    update!("users", [id: foreign_user.id], team_id: team_id)
    foreign = Fixtures.enroll(foreign_user)

    create_as = &Gdd.create_intent(attrs, &1)

    assert {:error, :unauthorized} = create_as.(peer.credential)
    assert {:error, :unauthorized} = create_as.(foreign.credential)
    assert {:error, :unauthorized_credential_class} = create_as.(world.session)

    # A non-host may only work in the room of a task that has no host.
    host = task(world).host_instance_id
    update!("tasks", [id: world.task_id], host_instance_id: nil)
    peer_world = %{world | instance: peer, worktree: %{local_id: nil}}

    World.admit!(peer_world, request_id: World.request!(world, access: :readonly))
    assert {:error, :unauthorized} = create_as.(peer.credential), "a chat run grants nothing"

    review = GddFixtures.stage_run!(peer_world, "review", subject: subject)
    update!("tasks", [id: world.task_id], host_instance_id: host)
    assert {:ok, _, :created} = create_as.(peer.credential)

    update!("runs", [id: review.run_id], state: "stopping")
    assert {:ok, _, :replayed} = create_as.(peer.credential)

    update!("runs", [id: review.run_id], state: "succeeded")
    assert {:error, :unauthorized} = create_as.(peer.credential)
    assert {:ok, _, :replayed} = create_as.(world.instance.credential)
  end

  test "the server derives the action key and an identical create replays", %{world: world} do
    subject = Fixtures.oid()
    intent = create!(world, "review", subject)

    assert intent.state == "pending"
    assert intent.action_key == Gdd.action_key(GddFixtures.intent_attrs(world, "review", subject))

    for overrides <- [%{}, %{action_key: intent.action_key}] do
      assert {:ok, %{id: id, state: "pending"}, :replayed} = create(world, "review", subject, overrides)
      assert id == intent.id
    end

    assert {:error, :action_key_mismatch} = create(world, "review", subject, %{action_key: "gdd:stage:review:forged"})
  end

  test "create is fenced by the task's current generation, contract and policy", %{world: world} do
    generation = task(world).mode_generation

    for {overrides, reason} <- [
          {%{mode_generation: generation + 1}, :mode_generation_mismatch},
          {%{contract_rev: 99}, :tuple_mismatch},
          {%{check_policy_sha256: :binary.copy(<<1>>, 32)}, :tuple_mismatch},
          {%{bundle_revision_id: Ecto.UUID.generate()}, :tuple_mismatch}
        ] do
      assert {:error, ^reason} = create(world, "review", Fixtures.oid(), overrides), inspect(overrides)
    end

    attrs = GddFixtures.intent_attrs(world, "review")
    update!("tasks", [id: world.task_id], check_policy_sha256: nil)
    assert {:error, :tuple_mismatch} = Gdd.create_intent(attrs, world.instance.credential)

    update!("tasks", [id: world.task_id], execution_mode: "interactive")
    assert {:error, :execution_mode_not_gdd} = Gdd.create_intent(attrs, world.instance.credential)
  end

  test "once pinned, a subject is frozen for its stage and the dependent stages", %{world: world} do
    [first, second, third] = Enum.map(1..3, fn _ -> Fixtures.oid() end)

    create!(world, "implement", first)
    create!(world, "simplify", second)
    assert {:error, :subject_frozen} = create(world, "implement", third)
    assert {:error, :subject_frozen} = create(world, "simplify", third)

    create!(world, "review", second)
    for stage <- ~w(gates publish), do: assert({:error, :subject_frozen} = create(world, stage, third), stage)
    create!(world, "gates", second)
  end

  test "a bundle is required, and publish needs a complete destination", %{world: world} do
    for {stage, overrides} <- [
          {"review", %{bundle_revision_id: nil}},
          {"publish", %{destination: nil}},
          {"publish", %{destination: Map.delete(GddFixtures.destination(), "expected_author")}}
        ] do
      assert {:error, :invalid_intent} = create(world, stage, Fixtures.oid(), overrides), inspect(overrides)
    end
  end
end
