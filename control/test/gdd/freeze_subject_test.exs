defmodule SymmetryControl.Gdd.FreezeSubjectTest do
  use SymmetryControl.DataCase

  import SymmetryControl.Gdd.Steps

  alias SymmetryControl.Fixtures.Gdd, as: GddFixtures

  setup do: %{world: GddFixtures.world()}

  test "a live writer stage run takes its subject once, under its claim", %{world: world} do
    run = run!(world, "simplify", freeze: false)
    oid = Fixtures.oid()
    intent = create!(world, "simplify", oid)

    assert row!("runs", id: run.run_id).subject_commit_oid == nil
    assert {:error, :ownership_lost} = admit(world, intent, run)
    assert {:error, :invalid_subject} = freeze_subject(world, run, "HEAD")
    assert {:error, :ownership_lost} = freeze_subject(world, run, oid, %{claim_id: Ecto.UUID.generate()})

    assert {:ok, %{"subject_commit_oid" => ^oid}} = freeze_subject(world, run, oid)
    assert {:ok, _} = freeze_subject(world, run, oid)
    assert {:error, :subject_frozen} = freeze_subject(world, run, Fixtures.oid())
    assert {:ok, _, :admitted} = admit(world, intent, run)
  end

  test "read-only, ended and expired runs cannot take a subject", %{world: world} do
    review = run!(world, "review")
    assert {:error, :ownership_lost} = freeze_subject(world, review, review.subject)

    writer = run!(world, "implement", freeze: false)
    World.travel!(writer, :expired)
    assert {:error, :ownership_lost} = freeze_subject(world, writer, Fixtures.oid())

    World.freeze!()
    update!("runs", [id: writer.run_id], state: "failed")
    assert {:error, :ownership_lost} = freeze_subject(world, writer, Fixtures.oid())
  end
end
