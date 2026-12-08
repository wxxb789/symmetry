# Shared policy, authorization, audit, snapshot, and HTTP gate modules for
# credentialed-provider-witness.exs. Loaded via Code.require_file/1; never executed directly.

defmodule CredentialedProviderWitness.Failure do
  defexception [:code, message: "witness check failed"]
end

defmodule CredentialedProviderWitness.Policy do
  import Ecto.Query
  alias SymmetryControl.Integrations.{ProviderAccess, ProviderActionIntent}
  alias SymmetryControl.Orchestration.Run
  alias SymmetryControl.Orchestration.Task, as: ControlTask
  alias SymmetryControl.Repo
  alias SymmetryControl.Workspaces.ProjectResource

  # Renamed from wxxb789/symmetry-0006h-provider-fixture on 2026-11-16; a GitHub rename keeps the
  # repository id and node id below, but changes every URL the API returns, so the comparisons in
  # this file must name the current repository.
  @fixture "wxxb789/symmetry-provider-sandbox"
  @repository_id 1_457_073_269
  @node_id "R_kgDOVtksdQ"
  @secret ~r/(?:gh[pousr]_[A-Za-z0-9_]{8,}|github_pat_[A-Za-z0-9_]+|Bearer\s+[A-Za-z0-9._~+\/-]{12,})/i

  def fixture, do: @fixture
  def repository_id, do: @repository_id
  def node_id, do: @node_id

  def transport_context, do: Agent.get(CredentialedProviderWitness.State, & &1)

  def set_context(context),
    do: Agent.update(CredentialedProviderWitness.State, &%{&1 | context: context})

  def validate_config!(config) do
    ensure!(
      Map.get(config, "repository", @fixture) == @fixture and
        Map.get(config, "repository_id", @repository_id) == @repository_id and
        Map.get(config, "repository_node_id", @node_id) == @node_id,
      "fixture_identity_mismatch"
    )

    ensure!(
      is_binary(config["namespace"]) and
        Regex.match?(~r/\A[A-Za-z0-9][A-Za-z0-9_.-]{7,79}\z/, config["namespace"]),
      "invalid_namespace"
    )

    ensure!(match?({:ok, _}, Ecto.UUID.cast(config["resource_id"])), "invalid_resource_id")
    ensure!(config["base_branch"] == "main", "invalid_base")

    Enum.each(["source_branch", "failure_branch"], fn key ->
      ensure!(
        is_binary(config[key]) and String.starts_with?(config[key], config["namespace"] <> "-") and
          Regex.match?(~r/\A[A-Za-z0-9_.\/-]+\z/, config[key]),
        "invalid_branch"
      )
    end)

    Enum.each(["success_subject", "failure_subject"], fn key ->
      subject = config[key]

      ensure!(
        is_map(subject) and
          Enum.sort(Map.keys(subject)) == ["commit", "resource_id", "tree_digest"] and
          subject["resource_id"] == config["resource_id"] and
          Regex.match?(~r/\A[0-9a-f]{40}\z/, subject["commit"]) and
          Regex.match?(~r/\Asha256:[0-9a-f]{64}\z/, subject["tree_digest"]),
        "invalid_subject"
      )
    end)

    ensure!(
      config["success_subject"]["commit"] != config["failure_subject"]["commit"],
      "subjects_must_differ"
    )
  end

  def preflight_invocation!(phase, config) do
    case phase do
      "setup" ->
        ensure!(not File.exists?(path("state.json")), "existing_state_refused")

        ensure!(
          is_nil(Repo.get(ProjectResource, config["resource_id"])),
          "existing_resource_refused"
        )

      phase when phase in ["timeout", "crash", "recover", "finish"] ->
        state = read!(path("state.json"))
        resource = Repo.get!(ProjectResource, config["resource_id"])

        ensure!(
          state["resource_id"] == config["resource_id"] and
            resource.project_id == state["project_id"] and
            resource.connection_id == state["connection_id"] and resource.provider == "github" and
            resource.kind == "repository" and resource.external_ref == @fixture and
            resource.metadata["repository_id"] == @repository_id and
            resource.metadata["repository_node_id"] == @node_id,
          "invocation_resource_mismatch"
        )

        authorize_state!(config, state)

      _ ->
        fail!("invalid_phase")
    end

    # The global broker can recover more than this resource. Inspect before it starts;
    # never delete, update or adopt another invocation's durable authorization.
    pending =
      Repo.all(
        from(i in ProviderActionIntent,
          where:
            i.state in ["accepted", "executing"] or
              (i.state == "unknown" and
                 fragment("COALESCE(?->>'readback_observed_at', '') = ''", i.failure))
        )
      )

    authorize_pending_intents!(pending, transport_context().authorizations)
  end

  def authorize_state!(config, state) do
    authorizations = invocation_authorizations(config, state)

    Enum.each(["success", "failure"], fn label ->
      context = state[label]
      task = Repo.get!(ControlTask, context["task_id"])
      run = Repo.get!(Run, context["run_id"])

      ensure!(
        task.input["subject"] == context["subject"] and run.task_id == task.id and
          run.runtime_id == context["runtime_id"] and task.work_item_id == context["work_item_id"] and
          task.goal_id == context["goal_id"],
        "invocation_claim_mismatch"
      )
    end)

    Agent.update(CredentialedProviderWitness.State, &%{&1 | authorizations: authorizations})
  end

  def invocation_authorizations(config, state) do
    labels = ["success", "failure", "timeout", "crash"]

    ensure!(
      Enum.sort(Map.keys(state["actions"])) == Enum.sort(labels),
      "invocation_actions_mismatch"
    )

    ids = Map.values(state["actions"])

    ensure!(
      length(Enum.uniq(ids)) == 4 and Enum.all?(ids, &match?({:ok, _}, Ecto.UUID.cast(&1))),
      "invocation_actions_mismatch"
    )

    Map.new(labels, fn label ->
      owner = if label == "failure", do: "failure", else: "success"
      context = state[owner]

      ensure!(
        context["subject"] == config[owner <> "_subject"] and
          context["subject_hash"] == subject_hash(context["subject"]) and
          context["project_id"] == state["project_id"] and
          state["resource_id"] == config["resource_id"],
        "invocation_subject_mismatch"
      )

      operation = if label in ["success", "failure"], do: "change.upsert", else: "change.update"
      branch = config[if(owner == "failure", do: "failure_branch", else: "source_branch")]

      {state["actions"][label],
       Map.merge(context, %{
         "resource_id" => config["resource_id"],
         "connection_id" => state["connection_id"],
         "action_id" => state["actions"][label],
         "operation" => operation,
         "target" => %{"kind" => "branches", "source_branch" => branch, "target_branch" => "main"},
         "input" => %{
           "title" => "#{config["namespace"]} #{label}",
           "body" => "Approved isolated Control broker acceptance witness: #{label}."
         }
       })}
    end)
  end

  def authorize_pending_intents!(intents, authorizations) do
    Enum.each(intents, fn intent ->
      authorization = authorizations[intent.action_id]
      ensure!(is_map(authorization), "unrelated_pending_intent")
      authorize_intent!(intent, authorization)
    end)
  end

  def authorize_intent!(intent, authorization) do
    fields = [
      :action_id,
      :operation,
      :resource_id,
      :connection_id,
      :project_id,
      :run_id,
      :task_id,
      :runtime_id,
      :work_item_id
    ]

    ensure!(
      Enum.all?(fields, &(Map.get(intent, &1) == authorization[Atom.to_string(&1)])) and
        intent.provider == "github" and intent.resource_kind == "repository" and
        intent.resource_external_ref == @fixture and intent.account_ref == "wxxb789",
      "outbound_intent_identity_mismatch"
    )

    input =
      case intent.operation do
        "change.upsert" ->
          Map.merge(
            authorization["input"],
            Map.take(authorization["target"], ["source_branch", "target_branch"])
          )

        "change.update" ->
          url = intent.input["pull_request_url"]

          ensure!(
            is_binary(url) and
              Regex.match?(
                ~r/\Ahttps:\/\/github\.com\/wxxb789\/symmetry-provider-sandbox\/pull\/[1-9][0-9]*\z/,
                url
              ),
            "outbound_target_mismatch"
          )

          Map.put(authorization["input"], "pull_request_url", url)
      end

    binding = %{
      "v" => 1,
      "action_id" => intent.action_id,
      "run_id" => intent.run_id,
      "task_id" => intent.task_id,
      "subject" => authorization["subject"],
      "repository" => %{"id" => @repository_id, "node_id" => @node_id},
      "operation" => intent.operation,
      "input" => input,
      "target" => authorization["target"],
      "title" => authorization["input"]["title"],
      "body" => authorization["input"]["body"]
    }

    ensure!(
      intent.input == input and intent.action_binding == binding,
      "outbound_action_binding_mismatch"
    )

    Map.put(authorization, "action_binding", binding)
  end

  def authorize_request!(method) do
    state = transport_context()

    context =
      if self() == state.controller and state.phase == "setup" and method == :get do
        state.context
      else
        job = Map.get(:sys.get_state(ProviderAccess).jobs, self())
        ensure!(is_map(job) and is_list(job.lock_key), "outbound_worker_not_authorized")
        action_ids = Map.keys(state.authorizations)

        matches =
          Repo.all(from(i in ProviderActionIntent, where: i.action_id in ^action_ids))
          |> Enum.filter(fn intent ->
            <<first::signed-32, second::signed-32, _::binary>> =
              :crypto.hash(:sha256, Ecto.UUID.dump!(intent.id))

            job.lock_key == [first, second] and
              (is_nil(job.intent_id) or job.intent_id == intent.id)
          end)

        ensure!(length(matches) == 1, "outbound_worker_not_authorized")
        intent = hd(matches)
        authorize_intent!(intent, state.authorizations[intent.action_id])
      end

    Process.put({CredentialedProviderWitness, :authorized_context}, context)
    context
  end

  def audit!(method, uri, result, request_body) do
    state = transport_context()

    context =
      Process.get({CredentialedProviderWitness, :authorized_context}) ||
        fail!("missing_transport_authorization")

    ensure!(redacted?(snapshots()) and evidence_redacted?(), "durable_redaction_failed")

    response =
      case result do
        {:ok, status, response_headers, body} ->
          if uri.path == "/repos/#{@fixture}" and status == 200 do
            ensure!(
              body["id"] == @repository_id and body["node_id"] == @node_id and
                body["full_name"] == @fixture,
              "remote_repository_identity_mismatch"
            )
          end

          if uri.path == "/user" and status == 200,
            do: ensure!(body["login"] == "wxxb789", "remote_identity_mismatch")

          %{
            provider_status: status,
            provider_request_id: response_headers["x-github-request-id"],
            rate_limit: %{
              used: response_headers["x-ratelimit-used"],
              remaining: response_headers["x-ratelimit-remaining"],
              resource: response_headers["x-ratelimit-resource"]
            },
            provider_object: safe_object(body)
          }

        {:error, _} ->
          %{provider_status: nil, transport_error: "unclassified; raw error discarded"}
      end

    row =
      Map.merge(response, %{
        phase: state.phase,
        method: method |> Atom.to_string() |> String.upcase(),
        host: uri.host,
        path: uri.path,
        query: uri.query,
        action_id: context["action_id"] || context[:action_id],
        operation: context["operation"] || context[:operation],
        resource_id: state.config["resource_id"],
        repository_id: @repository_id,
        repository_node_id: @node_id,
        subject: context["subject"],
        subject_hash: context["subject_hash"],
        code_base_sha: state.config["code_base_sha"],
        manifest_sha256: read!(path("source.json"))["manifest_sha256"],
        request_payload_sha256:
          if(is_nil(request_body), do: nil, else: hash(Jason.encode!(request_body))),
        intent_states: intent_states(),
        observed_at: DateTime.to_iso8601(DateTime.utc_now())
      })

    ensure!(redacted?(row), "audit_redaction_failed")
    {:ok, stream} = File.open(path("http.jsonl"), [:append, :binary])
    :ok = IO.binwrite(stream, Jason.encode!(row) <> "\n")
    :ok = :file.sync(stream)
    :ok = File.close(stream)
    File.chmod!(path("http.jsonl"), 0o600)

    if method == :patch and state.hold in ["timeout", "crash"] do
      ensure!(
        match?({:ok, status, _, _} when status in 200..299, result),
        "held_mutation_not_acknowledged"
      )

      Agent.update(CredentialedProviderWitness.State, &%{&1 | hold: nil})
      send(state.controller, {:provider_acknowledged, self(), state.hold})

      receive do
        :release_provider_response -> fail!("response_hold_must_not_release")
      end
    end

    result
  end

  def snapshots do
    id = transport_context().config["resource_id"]
    # Explicit safe field sets exclude machine/broker/lease tokens entirely.
    # OAuth patterns are checked without additional credential retrieval or
    # inspection of production Auth's transient request headers.
    %{
      connections:
        sql_rows(
          "SELECT jsonb_build_object('id',c.id,'provider',c.provider,'auth_type',c.auth_type,'account_ref',c.account_ref,'capabilities',c.capabilities,'status',c.status,'metadata',c.metadata) FROM external_connections c WHERE id IN (SELECT connection_id FROM project_resources WHERE id = $1::uuid)",
          id
        ),
      intents:
        sql_rows(
          "SELECT jsonb_build_object('id',i.id,'action_id',i.action_id,'operation',i.operation,'state',i.state,'run_id',i.run_id,'task_id',i.task_id,'resource_id',i.resource_id,'connection_id',i.connection_id,'action_binding',i.action_binding,'input',i.input,'result',i.result,'failure',i.failure,'request_hash',encode(i.request_hash,'hex')) FROM provider_action_intents i WHERE resource_id = $1::uuid",
          id
        ),
      runs:
        sql_rows(
          "SELECT jsonb_build_object('id',r.id,'task_id',r.task_id,'runtime_id',r.runtime_id,'generation',r.generation,'state',r.state,'claimed_runtime_epoch',r.claimed_runtime_epoch,'claim_id',r.claim_id,'provider_access_snapshot',r.provider_access_snapshot) FROM runs r JOIN tasks t ON t.id=r.task_id JOIN work_items w ON w.id=t.work_item_id WHERE w.repository_resource_id = $1::uuid",
          id
        )
    }
  end

  def snapshot!(label), do: write!("snapshots-#{label}.json", snapshots())

  def audits do
    if File.exists?(path("http.jsonl")) do
      File.stream!(path("http.jsonl")) |> Enum.map(&Jason.decode!/1)
    else
      []
    end
  end

  def mutation_count, do: Enum.count(audits(), &(&1["method"] in ["POST", "PATCH"]))

  def receipt_binding do
    config = transport_context().config

    %{
      resource_id: config["resource_id"],
      repository_id: @repository_id,
      repository_node_id: @node_id,
      success_subject: config["success_subject"],
      success_subject_hash: subject_hash(config["success_subject"]),
      failure_subject: config["failure_subject"],
      failure_subject_hash: subject_hash(config["failure_subject"]),
      subject_preparation_evidence: config["subject_preparation_evidence"],
      code_base_sha: config["code_base_sha"],
      code_head_sha: config["code_head_sha"],
      changed_source_manifest: config["changed_source_manifest"],
      manifest_sha256: read!(path("source.json"))["manifest_sha256"]
    }
  end

  # Complete Subject has three string fields; lexicographic key order is fixed.
  def subject_hash(subject) do
    "sha256:" <>
      hash([
        "{\"commit\":",
        Jason.encode!(subject["commit"]),
        ",\"resource_id\":",
        Jason.encode!(subject["resource_id"]),
        ",\"tree_digest\":",
        Jason.encode!(subject["tree_digest"]),
        "}"
      ])
  end

  def hash(data), do: :crypto.hash(:sha256, data) |> Base.encode16(case: :lower)
  def path(name), do: Path.join(transport_context().directory, name)
  def read!(file), do: file |> File.read!() |> Jason.decode!()

  def write!(name, value) do
    ensure!(redacted?(value), "evidence_redaction_failed")
    {:ok, stream} = File.open(path(name), [:write, :binary, :exclusive])
    File.chmod!(path(name), 0o600)
    :ok = IO.binwrite(stream, Jason.encode!(value, pretty: true) <> "\n")
    :ok = :file.sync(stream)
    :ok = File.close(stream)
  end

  def ensure!(true, _reason), do: :ok
  def ensure!(_, reason), do: fail!(reason)
  def fail!(reason), do: raise(CredentialedProviderWitness.Failure, code: reason)

  def safe_diagnostic(error, stacktrace) do
    exception_module =
      case error do
        %{__struct__: module} when is_atom(module) -> diagnostic_name(module)
        _ -> nil
      end

    top =
      case stacktrace do
        [{module, function, arity, location} | _]
        when is_atom(module) and is_atom(function) and is_list(location) ->
          argument_count =
            cond do
              is_integer(arity) and arity >= 0 and arity <= 255 -> arity
              is_list(arity) -> length(arity)
              true -> nil
            end

          file =
            case Keyword.get(location, :file) do
              value when is_binary(value) ->
                value |> Path.basename() |> diagnostic_file()

              value when is_list(value) ->
                value |> List.to_string() |> Path.basename() |> diagnostic_file()

              _ ->
                nil
            end

          line = Keyword.get(location, :line)

          %{
            stack_module: diagnostic_name(module),
            stack_function: diagnostic_name(function),
            stack_arity: argument_count,
            source_file: file,
            source_line:
              if(is_integer(line) and line > 0 and line <= 1_000_000, do: line, else: nil)
          }

        _ ->
          %{
            stack_module: nil,
            stack_function: nil,
            stack_arity: nil,
            source_file: nil,
            source_line: nil
          }
      end

    Map.put(top, :exception_module, exception_module)
  end

  defp safe_object(body) when is_map(body) do
    body
    |> Map.take(["id", "node_id", "number", "html_url", "sha", "full_name", "login"])
    |> Map.put("head", safe_ref(body["head"]))
    |> Map.put("base", safe_ref(body["base"]))
    |> Map.put("body_sha256", if(is_binary(body["body"]), do: hash(body["body"]), else: nil))
  end

  defp safe_object(_), do: nil

  defp safe_ref(ref) when is_map(ref) do
    %{
      sha: ref["sha"],
      ref: ref["ref"],
      repository_id: get_in(ref, ["repo", "id"]),
      repository_node_id: get_in(ref, ["repo", "node_id"])
    }
  end

  defp safe_ref(_), do: nil

  defp sql_rows(sql, id),
    do: Ecto.Adapters.SQL.query!(Repo, sql, [Ecto.UUID.dump!(id)]).rows |> Enum.map(&hd/1)

  defp intent_states do
    resource_id = transport_context().config["resource_id"]

    Repo.all(
      from(i in ProviderActionIntent,
        where: i.resource_id == ^resource_id,
        select: {i.action_id, i.state}
      )
    )
    |> Map.new()
  end

  defp evidence_redacted? do
    Enum.all?(File.ls!(transport_context().directory), fn name ->
      file = path(name)
      not File.regular?(file) or not Regex.match?(@secret, File.read!(file))
    end)
  end

  defp redacted?(value), do: not Regex.match?(@secret, Jason.encode!(value))

  defp diagnostic_name(value) do
    name = Atom.to_string(value)

    if byte_size(name) <= 160 and Regex.match?(~r/\A[A-Za-z0-9_.!?]+\z/, name),
      do: name,
      else: nil
  end

  defp diagnostic_file(name) do
    if byte_size(name) <= 200 and Regex.match?(~r/\A[A-Za-z0-9_.-]+\z/, name), do: name, else: nil
  end
end

defmodule CredentialedProviderWitness.HTTP do
  alias CredentialedProviderWitness.Policy
  @root "/repos/wxxb789/symmetry-provider-sandbox"

  def request(method, url, headers, body \\ nil) do
    uri = URI.parse(url)
    decoded_path = URI.decode(uri.path || "")

    safe_segments =
      not Enum.any?(String.split(decoded_path, "/"), &(&1 in [".", ".."])) and
        not String.contains?(decoded_path, ["\\", <<0>>])

    allowed_path =
      (method == :get and
         (uri.path == "/user" or uri.path == @root or
            Regex.match?(
              ~r"\A#{@root}/(?:git/ref/heads/[A-Za-z0-9_.%/-]+|git/commits/[0-9a-f]{40}|pulls(?:/[1-9][0-9]*)?)\z",
              uri.path || ""
            ))) or
        (method == :post and uri.path == @root <> "/pulls" and is_nil(uri.query)) or
        (method == :patch and Regex.match?(~r"\A#{@root}/pulls/[1-9][0-9]*\z", uri.path || "") and
           is_nil(uri.query))

    unless uri.scheme == "https" and uri.host == "api.github.com" and uri.port == 443 and
             is_nil(uri.userinfo) and is_nil(uri.fragment) and allowed_path and safe_segments do
      raise "provider_destination_not_allowlisted"
    end

    state = Policy.transport_context()

    if state.phase in ["recover", "finish"] and method != :get do
      send(state.controller, {:read_only_provider_write_blocked, self(), method})
      raise "provider_phase_read_only"
    end

    context = Policy.authorize_request!(method)
    if method != :get, do: authorize_write!(method, uri, body, context)
    result = SymmetryControl.Integrations.HTTP.request(method, url, headers, body)
    if method == :get, do: remember_targets(result, context)
    Policy.audit!(method, uri, result, body)
  end

  def authorize_write!(method, uri, body, %{"action_binding" => binding}) do
    digest = binding |> SymmetryControl.RequestHash.canonical() |> Base.encode16(case: :lower)
    marker = "<!-- symmetry-provider-action:v1:#{binding["action_id"]}:#{digest} -->"
    marked_body = if binding["body"] == "", do: marker, else: binding["body"] <> "\n\n" <> marker
    payload = %{"title" => binding["title"], "body" => marked_body}

    allowed =
      case method do
        :post ->
          binding["operation"] == "change.upsert" and uri.path == @root <> "/pulls" and
            body ==
              Map.merge(payload, %{
                "head" => binding["target"]["source_branch"],
                "base" => binding["target"]["target_branch"]
              })

        :patch ->
          observed = Process.get({__MODULE__, :observed_targets}, %{})
          paths = Map.get(observed, binding["action_id"], MapSet.new())

          target_matches =
            case binding["operation"] do
              "change.upsert" ->
                true

              "change.update" ->
                uri.path ==
                  String.replace(
                    binding["input"]["pull_request_url"],
                    "https://github.com/wxxb789/symmetry-provider-sandbox/pull/",
                    @root <> "/pulls/"
                  )

              _ ->
                false
            end

          target_matches and MapSet.member?(paths, uri.path) and body == payload

        _ ->
          false
      end

    unless allowed,
      do: raise(CredentialedProviderWitness.Failure, code: "outbound_write_not_authorized")

    :ok
  end

  def authorize_write!(_method, _uri, _body, _context),
    do: raise(CredentialedProviderWitness.Failure, code: "outbound_write_not_authorized")

  def remember_targets({:ok, status, _, body}, %{"action_binding" => binding})
      when status in 200..299 do
    paths =
      List.wrap(body)
      |> Enum.filter(fn pr ->
        is_map(pr) and is_integer(pr["number"]) and pr["number"] > 0 and
          pr["html_url"] ==
            "https://github.com/wxxb789/symmetry-provider-sandbox/pull/#{pr["number"]}" and
          get_in(pr, ["head", "sha"]) == binding["subject"]["commit"] and
          get_in(pr, ["head", "ref"]) == binding["target"]["source_branch"] and
          get_in(pr, ["base", "ref"]) == binding["target"]["target_branch"] and
          Enum.all?(["head", "base"], fn side ->
            get_in(pr, [side, "repo", "id"]) == binding["repository"]["id"] and
              get_in(pr, [side, "repo", "node_id"]) == binding["repository"]["node_id"]
          end)
      end)
      |> MapSet.new(&(@root <> "/pulls/#{&1["number"]}"))

    observed = Process.get({__MODULE__, :observed_targets}, %{})
    Process.put({__MODULE__, :observed_targets}, Map.put(observed, binding["action_id"], paths))
    :ok
  end

  def remember_targets(_result, _context), do: :ok
end
