defmodule SymmetryControl.PrReview.AdmissionTest do
  # async: false - provider config and the Req plug are application env.
  use SymmetryControl.DataCase, async: false

  import SymmetryControl.PrReviewWorld

  alias SymmetryControl.Contracts
  alias SymmetryControl.PrReview

  setup do
    configure()
    serve!()
    :ok
  end

  defp admit(request, poster), do: PrReview.admit(request.id, poster.credential)

  test "the first admit permits one COMMENT on the reviewed commit; replays only read back" do
    world = new()
    request = ready!(world)

    assert {:ok, submission, :admitted} = admit(request, world.poster)
    assert Contracts.validate("pr-review-submission", submission) == :ok

    assert %{
             "admission_disposition" => "fresh",
             "event" => "COMMENT",
             "expected_actor" => "symmetry-bot",
             "body_markdown" => "Draft."
           } = submission

    assert submission["commit_oid"] == head_oid()
    assert submission["task_id"] == request.task_id

    assert {:ok, replay, :replay_readback_only} = admit(request, world.poster)
    assert replay == %{submission | "admission_disposition" => "replay_readback_only"}
  end

  test "an Azure submission names its repository coordinates and reviewed iteration" do
    world = new("azure_devops")
    request = ready!(world)
    update!("pr_review_requests", [id: request.id], reviewed_iteration_id: 4)

    assert {:ok, submission, :admitted} = admit(request, world.poster)

    assert %{
             "provider" => "azure_devops",
             "organization" => "acme",
             "project" => "core",
             "repository_id" => "repo-ado",
             "iteration_id" => 4
           } = submission
  end

  test "another online dedicated poster takes over from an offline one" do
    world = new()
    request = ready!(world)
    backup = poster(world.user, "github", "symmetry-bot-backup")

    assert admit(request, backup) == {:error, :poster_principal_required}

    offline!(world.poster)
    assert {:ok, %{"expected_actor" => "symmetry-bot-backup"}, :admitted} = admit(request, backup)
    assert PrReview.get_request(request.id).admitted_poster_actor == "symmetry-bot-backup"
  end

  test "a draft whose live state no longer matches is refused and retired" do
    other = String.duplicate("9", 40)
    moved = put_in(github_meta()["head"]["sha"], other)

    github_world = new()
    azure_world = new("azure_devops")

    cases = [
      {:head_advanced, github_world, [github: github(meta: %{"head" => moved})], fn _ -> :ok end},
      {:pr_is_draft, github_world, [github: github(meta: %{"draft" => true})], fn _ -> :ok end},
      {:pr_not_open, github_world, [github: github(meta: %{"state" => "closed"})], fn _ -> :ok end},
      {:source_ref_missing, azure_world, [azure: azure(refs: false)], fn _ -> :ok end},
      {:pr_not_found, azure_world, [azure: status(404)], fn _ -> :ok end},
      {:policy_disabled, github_world, [],
       fn world -> update!("automation_triggers", [id: world.trigger.id], enabled: false) end}
    ]

    for {{error, world, fakes, arrange}, index} <- Enum.with_index(cases) do
      request = ready!(world, pr_number: 9 - index)
      serve!(fakes)
      arrange.(world)

      assert admit(request, world.poster) == {:error, error}, inspect(error)
      assert PrReview.get_request(request.id).state == "superseded", inspect(error)
    end
  end

  test "without provider configuration admission is refused but the draft is kept" do
    world = new()
    request = ready!(world)
    configure(providers: %{})

    assert admit(request, world.poster) == {:error, :provider_not_configured}
    assert PrReview.get_request(request.id).state == "awaiting_poster"
  end
end
