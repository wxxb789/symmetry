defmodule SymmetryControl.PrReviewWorld do
  @moduledoc """
  PR review fixtures plus an in-process GitHub, Azure DevOps and reviewer.

  `serve!/1` routes every `Req` call by host to these fakes (global env, so the
  calling test is `async: false`). Each request is also sent to the test process
  as `{:http, host, path, body}`.
  """

  import Plug.Conn
  import SymmetryControl.TestEnv

  alias SymmetryControl.Accounts.AutomationGrants
  alias SymmetryControl.Db
  alias SymmetryControl.Fixtures
  alias SymmetryControl.PrReview
  alias SymmetryControl.Repo

  @base String.duplicate("1", 40)
  @head String.duplicate("2", 40)
  @token "gh-provider-token"

  def base_oid, do: @base
  def head_oid, do: @head
  def provider_token, do: @token

  @doc "Reviewer and both providers configured; `overrides` replace whole keys."
  def configure(overrides \\ []) do
    defaults = [
      enabled: true,
      endpoint: "http://reviewer.test/review",
      api_key: "review-key",
      exportable_to_pr_review: [],
      providers: %{
        github: %{base_url: "http://github.test", token: @token},
        azure_devops: %{base_url: "http://ado.test", token: "ado-pat", organization: "acme", project: "core"}
      }
    ]

    put_env(:pr_review, Keyword.merge(defaults, overrides))
  end

  def unconfigure, do: configure(enabled: false, endpoint: nil, api_key: nil, providers: %{})

  @doc "Options: `:github`, `:azure`, `:reviewer` (each a `conn -> conn` fake)."
  def serve!(fakes \\ []) do
    previous = Application.fetch_env(:req, :default_options)
    routes = %{"github.test" => github(), "ado.test" => azure(), "reviewer.test" => reviewer()}

    overrides =
      for {key, host} <- [github: "github.test", azure: "ado.test", reviewer: "reviewer.test"],
          fake = fakes[key],
          into: %{},
          do: {host, fake}

    routes = Map.merge(routes, overrides)
    test = self()

    plug = fn conn ->
      {:ok, body, conn} = read_body(conn)
      send(test, {:http, conn.host, conn.request_path, body})
      routes[conn.host].(assign(conn, :body, body))
    end

    Application.put_env(:req, :default_options, plug: plug)

    ExUnit.Callbacks.on_exit(fn ->
      case previous do
        {:ok, old} -> Application.put_env(:req, :default_options, old)
        :error -> Application.delete_env(:req, :default_options)
      end
    end)
  end

  def status(code), do: fn conn -> send_resp(conn, code, "unavailable") end

  def json(conn, payload) do
    conn |> put_resp_content_type("application/json") |> send_resp(200, Jason.encode!(payload))
  end

  # --- GitHub ------------------------------------------------------------------

  @doc """
  Options: `:meta` (merged into PR metadata), `:files` (compare entries), `:diff`,
  `:blobs` (path => content), `:status` (PR number => HTTP status).
  """
  def github(opts \\ []) do
    fn conn ->
      case {conn.method, String.split(conn.request_path, "/", trim: true)} do
        {"GET", ["repos", "acme", "widgets", "pulls", number]} ->
          case get_in(opts, [:status, number]) do
            nil -> json(conn, Map.merge(github_meta(), Keyword.get(opts, :meta, %{})))
            code -> send_resp(conn, code, "")
          end

        {"GET", ["repos", "acme", "widgets", "compare", _range]} ->
          if get_req_header(conn, "accept") == ["application/vnd.github.v3.diff"] do
            send_resp(conn, 200, Keyword.get(opts, :diff, "diff --git a/src/a.ts b/src/a.ts\n+export const a = 1;\n"))
          else
            files = Keyword.get(opts, :files, [%{"filename" => "src/a.ts", "status" => "modified"}])
            json(conn, %{"base_commit" => %{"sha" => @base}, "commits" => [%{"sha" => @head}], "files" => files})
          end

        {"GET", ["repos", "acme", "widgets", "contents" | segments]} ->
          path = Enum.map_join(segments, "/", &URI.decode/1)
          content = Map.get(Keyword.get(opts, :blobs, %{}), path, "content of #{path}\n")
          json(conn, %{"content" => Base.encode64(content)})

        _other ->
          send_resp(conn, 404, "unexpected")
      end
    end
  end

  def github_meta do
    %{
      "head" => %{"sha" => @head},
      "base" => %{"sha" => @base, "repo" => %{"full_name" => "acme/widgets"}},
      "state" => "open",
      "draft" => false,
      "title" => "Add widget",
      "body" => "Please review.",
      "user" => %{"login" => "mallory"}
    }
  end

  # --- Azure DevOps ------------------------------------------------------------

  @doc """
  Options: `:meta`, `:status` (PR number => HTTP status), `:refs` (false = no
  refs), `:changes` (diff entries), `:items` (`(path, oid) -> {type, body} | 404`).
  """
  def azure(opts \\ []) do
    fn conn ->
      query = URI.decode_query(conn.query_string)

      case {conn.method, conn.request_path |> String.split("/", trim: true) |> Enum.drop(6)} do
        {"GET", ["pullrequests", number]} ->
          case get_in(opts, [:status, number]) do
            nil -> json(conn, Map.merge(azure_meta(), Keyword.get(opts, :meta, %{})))
            code -> send_resp(conn, code, "")
          end

        {"GET", ["refs"]} ->
          {name, oid} = if query["filter"] == "heads/feature", do: {"feature", @head}, else: {"main", @base}
          refs = [%{"name" => "refs/heads/#{name}", "objectId" => oid}]
          json(conn, %{"value" => if(Keyword.get(opts, :refs, true), do: refs, else: [])})

        {"GET", ["pullRequests", _number, "iterations"]} ->
          iteration = %{
            "id" => 4,
            "sourceRefCommit" => %{"commitId" => @head},
            "targetRefCommit" => %{"commitId" => @base}
          }

          json(conn, %{"value" => [iteration]})

        {"GET", ["diffs", "commits"]} ->
          changes = Keyword.get(opts, :changes, [change("edit", "/src/a.ts")])
          json(conn, %{"allChangesIncluded" => true, "changes" => changes})

        {"GET", ["items"]} ->
          items = Keyword.get(opts, :items, fn path, oid -> {"text/plain", "#{path} at #{binary_part(oid, 0, 1)}\n"} end)

          case items.(query["path"], query["versionDescriptor.version"]) do
            {type, body} -> conn |> put_resp_content_type(type) |> send_resp(200, body)
            code -> send_resp(conn, code, "")
          end

        _other ->
          send_resp(conn, 404, "unexpected")
      end
    end
  end

  def change(type, path), do: %{"changeType" => type, "item" => %{"path" => path}}

  def azure_meta do
    %{
      "status" => "active",
      "isDraft" => false,
      "sourceRefName" => "refs/heads/feature",
      "targetRefName" => "refs/heads/main",
      "title" => "ADO PR",
      "description" => "desc",
      "createdBy" => %{"uniqueName" => "dev@acme.com"}
    }
  end

  # --- Reviewer ----------------------------------------------------------------

  def review_result do
    %{
      "schema_version" => "symmetry.v2.pr_review_result",
      "summary_markdown" => "One medium finding.",
      "findings" => [%{"path" => "src/a.ts", "line" => 1, "severity" => "medium", "body" => "Unused export."}]
    }
  end

  @doc "`respond.(packet_id)` returns the nested `output_text`."
  def reviewer(respond \\ &Jason.encode!(Map.put(review_result(), "packet_id", &1))) do
    fn conn ->
      %{"messages" => [_system, %{"content" => user}]} = Jason.decode!(conn.assigns.body)
      [_, packet] = Regex.run(~r/<exported-pr-packet>\n(.*)\n<\/exported-pr-packet>/s, user)
      json(conn, %{"output_text" => respond.(Jason.decode!(packet)["packet_id"])})
    end
  end

  # --- Database fixtures -------------------------------------------------------

  @doc "`%{user, project, provider, poster, repository, trigger}` for one provider."
  def new(provider \\ "github") do
    user = Fixtures.user()
    project = Fixtures.project()

    repository_attrs =
      case provider do
        "github" -> %{provider: provider, full_name: "acme/widgets", external_id: "repo-gh"}
        "azure_devops" -> %{provider: provider, full_name: "acme/core/repo-ado", external_id: "repo-ado"}
      end

    repository = Fixtures.repository(project, repository_attrs)

    {trigger, _secret} =
      Fixtures.trigger(repository, %{provider: provider, organization: "acme", project_name: "core"})

    actor = "symmetry-bot"

    %{
      user: user,
      project: project,
      provider: provider,
      poster: poster(user, provider, actor),
      repository: repository,
      trigger: trigger
    }
  end

  def poster(user, provider, actor) do
    instance = Fixtures.enroll(user, instance_kind: "automation")

    {:ok, _} =
      AutomationGrants.authorize_dedicated_poster(instance.id, user.id, %{provider: provider, actor: actor})

    instance
  end

  def offline!(instance) do
    Db.update!("instances", [id: instance.id], last_heartbeat_at: DateTime.shift(DateTime.utc_now(), minute: -30))
  end

  @doc "Ingests a bound delivery; returns `{:created | :duplicate, request}`."
  def ingest(world, overrides \\ %{}) do
    attrs =
      Map.merge(
        %{
          provider: world.provider,
          pr_number: 12,
          base_oid: @base,
          head_oid: @head,
          is_draft: false,
          trigger_policy_rev: 1
        },
        Map.new(overrides)
      )

    {:ok, result} = Repo.transaction(fn -> PrReview.ingest_delivery!(attrs, world.trigger) end)
    result
  end

  def request!(world, overrides \\ %{}), do: world |> ingest(overrides) |> elem(1)

  @doc "An Azure delivery before live ref binding (no OIDs yet)."
  def unbound!(world, delivery_id, pr_number \\ 12),
    do: request!(world, pr_number: pr_number, unbound: true, delivery_id: delivery_id, base_oid: nil, head_oid: nil)

  @doc "A bound request with a reviewed draft waiting for the poster."
  def ready!(world, overrides \\ %{}) do
    request = request!(world, overrides)

    Db.update!("pr_review_requests", [id: request.id],
      state: "awaiting_poster",
      review_body: "Draft.",
      reviewed_head_oid: request.head_oid
    )

    PrReview.get_request(request.id)
  end

  def inbox(world, task_id) do
    %{id: room_id} = Db.row!("workrooms", task_id: task_id)
    Db.count("user_inbox_items", workroom_id: room_id, user_id: world.user.id)
  end
end
