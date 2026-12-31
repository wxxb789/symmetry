defmodule SymmetryControl.ArchiveWorld do
  @moduledoc """
  One team member, their instance, a project with a repository, and verbs to fill
  the archive.

      world = ArchiveWorld.new()
      %{id: session_id, turn_ids: [turn_id]} = ArchiveWorld.session!(world, ["content"])
  """

  alias SymmetryControl.Archive.Dreaming.Commit
  alias SymmetryControl.Archive.Quarantine
  alias SymmetryControl.Credentials
  alias SymmetryControl.Credentials.TeamCredential
  alias SymmetryControl.Db
  alias SymmetryControl.Fixtures
  alias SymmetryControl.Fixtures.Archive
  alias SymmetryControl.Repo

  def new(opts \\ []) do
    user = Keyword.get_lazy(opts, :user, fn -> Fixtures.user() end)
    project_id = Keyword.get_lazy(opts, :project_id, fn -> Fixtures.project() end)
    repository_id = Fixtures.repository(project_id)

    %{
      user: user,
      instance: Fixtures.enroll(user, Map.take(Map.new(opts), [:instance_kind])),
      project_id: project_id,
      repository_id: repository_id,
      repository: Db.row!("repositories", id: repository_id).full_name
    }
  end

  @doc "The member's portal session credential (quarantine and memory review)."
  def member(world), do: Fixtures.sign_in(world.user)

  def quarantine(world, turn_ids, extra \\ %{}),
    do: Quarantine.quarantine(member(world), Map.put(extra, "turn_ids", turn_ids))

  def recall_credential(world), do: Fixtures.recall(world.instance).credential

  @doc """
  Ingests one session. `turns` are content strings (numbered from 1) or
  `Archive.turn/3` maps. Returns `%{id:, turn_ids:, response:, body:}`.
  """
  def session!(world, turns, attrs \\ %{}) do
    body = body(world, turns, attrs)
    %{"sessions" => [session]} = Archive.ingest!(world.instance, body)

    %{
      id: session["session_id"],
      turn_ids: Enum.map(session["turns"], & &1["turn_id"]),
      response: session,
      body: body
    }
  end

  def body(world, turns, attrs \\ %{}) do
    turns =
      turns
      |> Enum.with_index(1)
      |> Enum.map(fn
        {content, seq} when is_binary(content) -> Archive.turn(seq, content)
        {turn, _seq} -> turn
      end)

    Archive.body(world.instance, world.repository, [Map.put(Map.new(attrs), "turns", turns)])
  end

  @doc """
  A memory note with one current revision, inserted directly. Options: `:state`,
  `:slug`, `:title`, `:summary`, `:body`, `:disposition`, `:author` (`"human"` or
  `"dream_worker"`), `:inputs` (turn ids of its lineage).
  """
  def note!(world, opts \\ []) do
    note_id =
      Db.insert!("memory_notes", %{
        project_id: world.project_id,
        slug: Keyword.get_lazy(opts, :slug, fn -> Fixtures.unique("note") end),
        category: "repo_gotcha",
        state: Keyword.get(opts, :state, "active")
      })

    revision_id = revision!(world, note_id, opts)
    Db.update!("memory_notes", [id: note_id], current_revision_id: revision_id)
    %{note_id: note_id, revision_id: revision_id}
  end

  @doc "A further revision of a note; the note's current revision is left unchanged."
  def revision!(world, note_id, opts \\ []) do
    revision_id =
      Db.insert!("memory_revisions", %{
        note_id: note_id,
        project_id: world.project_id,
        revision: Db.count("memory_revisions", note_id: note_id) + 1,
        title: Keyword.get(opts, :title, "Title"),
        summary_line: Keyword.get(opts, :summary, "Summary"),
        body_markdown: Keyword.get(opts, :body, "Body"),
        authored_by_kind: Keyword.get(opts, :author, "dream_worker"),
        disposition: Keyword.get(opts, :disposition, "proposed")
      })

    for turn_id <- Keyword.get(opts, :inputs, []) do
      Db.insert!("memory_revision_inputs", %{revision_id: revision_id, turn_id: turn_id})
    end

    revision_id
  end

  # Managed runs

  @doc "An archive world over an `ExecutionWorld`, for sessions collected from its runs."
  def of_execution(execution) do
    repository_id = Fixtures.repository(execution.project_id)

    execution
    |> Map.take([:user, :instance, :project_id])
    |> Map.merge(%{
      repository_id: repository_id,
      repository: Db.row!("repositories", id: repository_id).full_name
    })
  end

  def managed_attrs(run), do: %{"origin" => "symmetry_run", "run_id" => run.run_id}

  @doc "A team credential; returns its id."
  def team_credential!(name, attrs \\ %{}) do
    Repo.insert!(
      struct!(
        %TeamCredential{
          id: Ecto.UUID.generate(),
          team_id: Fixtures.team().id,
          name: name,
          kind: "OPENAI_API_KEY",
          ciphertext: "secret-" <> name
        },
        attrs
      )
    ).id
  end

  @doc "Fetches the named credential for the run, which records the grant."
  def fetch_credential(execution, run, name) do
    Credentials.fetch(
      execution.instance.id,
      name,
      %{"run_id" => run.run_id, "claim_id" => run.claim_id},
      execution.instance.credential
    )
  end

  # Dreaming

  @doc """
  Sets the Dream config for this test (`async: false`). Defaults make one eligible
  session enough and use `StubModel`; `:stub` is its `prompt -> result` function.
  """
  def dream_env(overrides \\ []) do
    defaults = [
      min_sessions: 1,
      daily_budget_microusd: 10_000_000,
      attempt_budget_microusd: 100_000,
      model: SymmetryControl.ArchiveWorld.StubModel
    ]

    config = Application.get_env(:symmetry_control, :dreaming, [])

    SymmetryControl.TestEnv.put_env(
      :dreaming,
      config |> Keyword.merge(defaults) |> Keyword.merge(overrides)
    )
  end

  @doc "A proposal citing `excerpt` from the claim's turn that contains it (nil: no citation)."
  def proposal(claim, slug, excerpt) do
    turn = excerpt && Enum.find(claim.turns, &(&1["content_text"] =~ excerpt))
    turn_id = if turn, do: turn["turn_id"], else: hd(claim.turns)["turn_id"]
    citations = if excerpt, do: [%{"turn_id" => turn_id, "excerpt" => excerpt}], else: []

    %{
      "notes" => [
        %{
          "slug" => slug,
          "category" => "repo_gotcha",
          "title" => "Title " <> slug,
          "summary_line" => "Summary",
          "body_markdown" => "Body of " <> slug,
          "citations" => citations
        }
      ]
    }
  end

  def commit(claim, proposal), do: Commit.commit(claim.claim_id, claim.attempt_id, claim.owner, proposal)

  defmodule StubModel do
    @moduledoc "Dream model adapter that runs the function configured as `:stub`."
    @behaviour SymmetryControl.Archive.Dreaming.Model

    @impl true
    def propose(prompt), do: Application.fetch_env!(:symmetry_control, :dreaming)[:stub].(prompt)
  end
end
