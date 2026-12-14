defmodule SymmetryControl.PrReview.PosterAuth do
  @moduledoc """
  Dedicated Mode 3 PR review poster qualification and lookup.

  Ordinary automation enrollment never qualifies as a poster principal:
  an operator must explicitly authorize `dedicated_poster: true`, bind
  `poster_provider` and `poster_actor`, and the instance must be active,
  unrevoked, and online (recent heartbeat within `@online_window_seconds`).
  """

  import Ecto.Query

  alias SymmetryControl.Accounts.Credential
  alias SymmetryControl.Accounts.Instance
  alias SymmetryControl.Clock
  alias SymmetryControl.Repo
  alias SymmetryControl.UUID

  @online_window_seconds 300

  @doc "Verifies that the credential belongs to an authorized dedicated poster."
  @spec verify_poster(Credential.t() | String.t(), String.t() | nil) ::
          {:ok, map()} | {:error, :poster_principal_required}
  def verify_poster(cred_or_id, expected_provider \\ nil)

  def verify_poster(
        %Credential{
          kind: :instance_token,
          instance_id: id,
          record: %Instance{
            instance_kind: "automation",
            dedicated_poster: true,
            poster_provider: provider,
            poster_actor: actor,
            revoked_at: nil,
            status: "active"
          }
        },
        expected_provider
      )
      when is_binary(id) and is_binary(provider) and is_binary(actor) and actor != "" do
    if is_nil(expected_provider) or provider == expected_provider do
      {:ok, %{id: id, provider: provider, actor: actor}}
    else
      {:error, :poster_principal_required}
    end
  end

  def verify_poster(%Credential{kind: :instance_token, instance_id: id}, expected_provider) when is_binary(id) do
    verify_poster_id(id, expected_provider)
  end

  def verify_poster(instance_id, expected_provider) when is_binary(instance_id) do
    verify_poster_id(instance_id, expected_provider)
  end

  def verify_poster(_other, _expected_provider), do: {:error, :poster_principal_required}

  @doc "Verifies an instance UUID against the database for dedicated poster authorization."
  @spec verify_poster_id(String.t(), String.t() | nil) ::
          {:ok, map()} | {:error, :poster_principal_required}
  def verify_poster_id(instance_id, expected_provider \\ nil) do
    case Ecto.UUID.cast(instance_id) do
      {:ok, uuid} ->
        row =
          Repo.one(
            from(i in "instances",
              where:
                i.id == type(^uuid, :binary_id) and i.instance_kind == "automation" and
                  i.dedicated_poster == true and i.status == "active" and is_nil(i.revoked_at) and
                  not is_nil(i.poster_provider) and not is_nil(i.poster_actor),
              select: %{id: i.id, provider: i.poster_provider, actor: i.poster_actor}
            )
          )

        cond do
          is_nil(row) or String.trim(row.actor) == "" ->
            {:error, :poster_principal_required}

          not is_nil(expected_provider) and row.provider != expected_provider ->
            {:error, :poster_principal_required}

          true ->
            {:ok, %{id: uuid, provider: row.provider, actor: row.actor}}
        end

      :error ->
        {:error, :poster_principal_required}
    end
  end

  @doc """
  Locks and revalidates the dedicated poster `instances` row `FOR UPDATE` inside an
  atomic admission transaction AFTER network preflight (P1-07), preventing concurrent
  revocation or capability rebinding from racing past a stale pre-preflight snapshot.
  """
  @spec lock_and_verify_poster!(String.t(), String.t()) :: map()
  def lock_and_verify_poster!(instance_id, expected_provider) do
    case Ecto.UUID.cast(instance_id) do
      {:ok, uuid} ->
        row =
          Repo.one(
            from(i in "instances",
              where: i.id == type(^uuid, :binary_id),
              select: %{
                id: i.id,
                instance_kind: i.instance_kind,
                dedicated_poster: i.dedicated_poster,
                poster_provider: i.poster_provider,
                poster_actor: i.poster_actor,
                status: i.status,
                revoked_at: i.revoked_at
              },
              lock: "FOR UPDATE"
            )
          )

        if not is_nil(row) and row.instance_kind == "automation" and row.dedicated_poster == true and
             row.status == "active" and is_nil(row.revoked_at) and
             row.poster_provider == expected_provider and
             is_binary(row.poster_actor) and String.trim(row.poster_actor) != "" do
          %{id: uuid, provider: row.poster_provider, actor: String.trim(row.poster_actor)}
        else
          Repo.rollback(:poster_principal_required)
        end

      :error ->
        Repo.rollback(:poster_principal_required)
    end
  end

  @doc "True when `instance_id` is currently an online, active dedicated poster for `provider`."
  @spec poster_online?(String.t() | nil, String.t()) :: boolean()
  def poster_online?(nil, _provider), do: false

  def poster_online?(instance_id, provider) when provider in ["github", "azure_devops"] do
    cutoff = DateTime.shift(Clock.now(), second: -@online_window_seconds)

    case Ecto.UUID.cast(instance_id) do
      {:ok, uuid} ->
        Repo.exists?(
          from(i in "instances",
            where:
              i.id == type(^uuid, :binary_id) and i.instance_kind == "automation" and
                i.dedicated_poster == true and i.poster_provider == ^provider and
                not is_nil(i.poster_actor) and i.status == "active" and is_nil(i.revoked_at) and
                not is_nil(i.last_heartbeat_at) and i.last_heartbeat_at >= ^cutoff
          )
        )

      :error ->
        false
    end
  end

  def poster_online?(_instance_id, _provider), do: false

  @doc """
  Finds an online, active, operator-authorized dedicated poster instance for
  `(team_id, provider)`. Offline posters (stale/missing `last_heartbeat_at`) do
  NOT qualify for automated readiness (P1-07, P2-02).
  """
  @spec find_online_poster(String.t(), String.t()) :: map() | nil
  def find_online_poster(team_id, provider) when provider in ["github", "azure_devops"] do
    cutoff = DateTime.shift(Clock.now(), second: -@online_window_seconds)

    case Repo.one(
           from(i in "instances",
             join: u in "users",
             on: u.id == i.owner_user_id,
             where:
               u.team_id == type(^team_id, :binary_id) and i.instance_kind == "automation" and
                 i.dedicated_poster == true and i.poster_provider == ^provider and
                 not is_nil(i.poster_actor) and i.status == "active" and is_nil(i.revoked_at) and
                 not is_nil(i.last_heartbeat_at) and i.last_heartbeat_at >= ^cutoff,
             order_by: [asc: i.inserted_at, asc: i.id],
             limit: 1,
             select: %{id: i.id, provider: i.poster_provider, actor: i.poster_actor}
           )
         ) do
      nil -> nil
      row -> %{id: UUID.string(row.id), provider: row.provider, actor: row.actor}
    end
  end

  def find_online_poster(_team_id, _provider), do: nil

  @doc "Looks up the bound poster actor for an assigned poster instance id."
  @spec poster_actor_for_instance(String.t() | nil) :: String.t() | nil
  def poster_actor_for_instance(nil), do: nil

  def poster_actor_for_instance(instance_id) do
    case Ecto.UUID.cast(instance_id) do
      {:ok, uuid} ->
        Repo.one(
          from(i in "instances",
            where: i.id == type(^uuid, :binary_id) and i.dedicated_poster == true,
            select: i.poster_actor
          )
        )

      :error ->
        nil
    end
  end

  @doc "Validates a positive poster receipt against request identity, provider, actor, commit, and iteration."
  @spec valid_positive_receipt?(map(), term()) :: boolean()
  def valid_positive_receipt?(request, receipt) when is_map(receipt) do
    review_id = Map.get(receipt, "review_id")
    commit_oid = Map.get(receipt, "commit_oid") || Map.get(receipt, "head_oid")
    outcome = Map.get(receipt, "outcome")
    provider_ok? = Map.get(receipt, "provider") == request.provider
    # P1-07: Use the FROZEN `admitted_poster_actor` recorded at admission (NEVER reading
    # mutable instance metadata at settlement!) and require POSITIVE observed actor evidence!
    expected_actor = Map.get(request, :admitted_poster_actor)
    observed_actor = Map.get(receipt, "actor")

    actor_ok? =
      is_binary(expected_actor) and String.trim(expected_actor) != "" and
        is_binary(observed_actor) and String.trim(observed_actor) != "" and
        String.downcase(String.trim(observed_actor)) == String.downcase(String.trim(expected_actor))

    iteration_ok? =
      if request.provider == "azure_devops" and is_integer(request.reviewed_iteration_id) do
        Map.get(receipt, "iteration_id") == request.reviewed_iteration_id
      else
        true
      end

    provider_ok? and
      actor_ok? and
      outcome in ["posted", "found", "created"] and
      is_integer(review_id) and review_id >= 1 and
      commit_oid == (request.reviewed_head_oid || request.head_oid) and
      iteration_ok?
  end

  def valid_positive_receipt?(_request, _receipt), do: false

  @doc "Loads repository and trigger coordinates for a submission envelope."
  @spec repository_coordinates(String.t(), String.t() | nil, String.t() | nil) :: map()
  def repository_coordinates(repository_id, trigger_id, poster_actor) do
    repository =
      Repo.one(
        from(r in "repositories",
          where: r.id == type(^repository_id, :binary_id),
          select: %{full_name: r.full_name, external_id: r.external_id, project_id: r.project_id}
        )
      )

    trigger =
      if is_binary(trigger_id) do
        Repo.one(
          from(t in "automation_triggers",
            where: t.id == type(^trigger_id, :binary_id),
            select: %{organization: t.organization, project_name: t.project_name}
          )
        )
      end

    project_slug =
      if repository,
        do: Repo.one(from(p in "projects", where: p.id == ^repository.project_id, select: p.slug))

    expected_actor =
      poster_actor ||
        :symmetry_control
        |> Application.get_env(:pr_review, [])
        |> Keyword.get(:poster_actor)

    %{
      repository: repository && repository.full_name,
      external_id: repository && repository.external_id,
      organization: trigger && trigger.organization,
      project: (trigger && trigger.project_name) || project_slug,
      expected_actor: expected_actor
    }
  end

  @doc "Builds a closed `symmetry.v2.pr_review_submission` envelope."
  @spec submission(map(), map(), String.t()) :: map()
  def submission(request, repository, disposition) do
    %{
      "schema_version" => "symmetry.v2.pr_review_submission",
      "task_id" => request.task_id,
      "request_id" => request.id,
      "action_key" => request.action_key,
      "admission_disposition" => disposition,
      "provider" => request.provider,
      "repository" => repository.repository,
      "organization" => repository.organization,
      "repository_id" => repository.external_id,
      "project" => repository.project,
      "expected_actor" => repository.expected_actor,
      "pr_number" => request.pr_number,
      "commit_oid" => request.reviewed_head_oid || request.head_oid,
      "iteration_id" => request.reviewed_iteration_id,
      "event" => "COMMENT",
      "body_markdown" => request.review_body
    }
  end
end
