defmodule SymmetryControl.PrReview.Packet do
  @moduledoc """
  Bounded, read-only exported evidence packet for an external PR review.

  Security & immutability guarantees:
  - Fetches diff & changed files by immutable `(base_oid, head_oid)` comparison refs
    inside verified repository scope, rejecting ANY drift of base, head, state, or
    draft flag across metadata and comparison calls.
  - Filters prohibited paths (`.git/`, `.agents/`, `.claude/`, `.codex/`, `.opencode/`,
    `.github/hooks/`, `hooks/`, `skills/`, `.mcp.json`, `.env*`, SSH keys) out of BOTH
    raw unified diff hunks (checking both old `a/` and new `b/` paths on renames) AND
    head blob fetches!
  - Exports `docs` ONLY when explicitly granted by a trusted `exportable_to_pr_review`
    manifest/allowlist (`config[:exportable_to_pr_review]` or trusted doc flag).
  - Enforces streaming HTTP byte caps and cumulative packet byte caps BEFORE reading
    further blobs, validates the assembled packet against `pr-review-packet.schema.json`,
    and truncates individual untrusted metadata fields BEFORE wrapping in
    `<untrusted-pr-data>...</untrusted-pr-data>` so closing delimiters are never truncated.
  """

  alias SymmetryControl.Contracts
  alias SymmetryControl.PrReview.Http
  alias SymmetryControl.PrReview.Scrub
  alias SymmetryControl.Settings

  @max_file_bytes 65_536
  @max_files 200
  @max_docs 20
  @github_compare_cap 300
  @azure_diff_page_size 100
  @azure_diff_max_pages 25
  @max_total_bytes 1_048_576
  @max_http_bytes 2_097_152

  defdelegate scrub_secrets(text), to: Scrub
  defdelegate allowed_export_path?(old_path, new_path), to: Scrub
  defdelegate filter_unified_diff(raw_diff), to: Scrub

  @type error ::
          :provider_unsupported
          | :provider_not_configured
          | :head_advanced
          | :base_changed
          | :pr_not_open
          | :pr_not_found
          | :source_ref_missing
          | :fork_pr_unsupported
          | :diff_truncated
          | :packet_too_large
          | :upstream_too_large
          | :schema_invalid
          | {:upstream_status, non_neg_integer()}
          | {:upstream_transport, term()}
          | :invalid_upstream_body

  @doc "Builds one schema-validated packet for a durable review request."
  @spec build(map()) :: {:ok, map()} | {:error, error()}
  def build(%{provider: "github"} = request), do: build_github(request)
  def build(%{provider: "azure_devops"} = request), do: build_azure(request)
  def build(_request), do: {:error, :provider_unsupported}

  @doc """
  Revalidates live provider PR state immediately before poster admission.

  Returns `{:ok, %{base_oid, head_oid, iteration_id}}` when the PR is still open,
  non-draft (matching request), and bound to the exact `(base_oid, head_oid)` tuple.
  """
  @spec verify_live_for_admission(map()) :: {:ok, map()} | {:error, error()}
  def verify_live_for_admission(%{provider: "github"} = request) do
    with {:ok, config} <- github_config(),
         {:ok, meta} <- fetch_github_metadata(request, config),
         :ok <- verify_github_live(meta, request) do
      {:ok,
       %{
         base_oid: get_in(meta, ["base", "sha"]),
         head_oid: get_in(meta, ["head", "sha"]),
         iteration_id: nil
       }}
    end
  end

  def verify_live_for_admission(%{provider: "azure_devops"} = request) do
    with {:ok, config} <- azure_config(),
         {:ok, meta} <- fetch_azure_metadata(request, config) do
      verify_azure_live(meta, request, config)
    end
  end

  def verify_live_for_admission(_request), do: {:error, :provider_unsupported}

  @doc "True when provider evidence credentials are configured for `provider`."
  @spec provider_configured?(String.t()) :: boolean()
  def provider_configured?("github"), do: match?({:ok, _}, github_config())
  def provider_configured?("azure_devops"), do: match?({:ok, _}, azure_config())
  def provider_configured?(_provider), do: false

  @doc """
  Resolves live authenticated Azure DevOps PR refs (`sourceRefName`, `targetRefName`),
  exact live ref OIDs, draft status, and latest iteration ID BEFORE binding an Azure
  webhook trigger into an actionable review request (P1-11).
  """
  @spec resolve_azure_live_binding(map()) :: {:ok, map()} | {:error, error()}
  def resolve_azure_live_binding(request) do
    with {:ok, config} <- azure_config(),
         {:ok, meta} <- fetch_azure_metadata(request, config) do
      {org, proj, repo_id} = azure_coords(request, config)
      source_ref = Map.get(meta, "sourceRefName")
      target_ref = Map.get(meta, "targetRefName")

      cond do
        Map.get(meta, "status") != "active" ->
          {:error, :pr_not_open}

        not is_binary(source_ref) or not is_binary(target_ref) ->
          {:error, :invalid_upstream_body}

        true ->
          with {:ok, {src_proj, src_repo_id}} <- resolve_azure_source_repo(meta, proj, repo_id),
               {:ok, live_head} <- fetch_azure_ref_oid(org, src_proj, src_repo_id, source_ref, config),
               {:ok, live_base} <- fetch_azure_ref_oid(org, proj, repo_id, target_ref, config),
               {:ok, iter_id} <-
                 fetch_azure_latest_iteration(org, proj, repo_id, request.pr_number, live_base, live_head, config) do
            {:ok,
             %{
               base_oid: live_base,
               head_oid: live_head,
               is_draft: Map.get(meta, "isDraft", false) == true,
               iteration_id: iter_id,
               source_ref_name: source_ref,
               target_ref_name: target_ref
             }}
          end
      end
    end
  end

  # P1-11: Resolve Azure fork PR source repository from `forkSource.repository` instead of
  # querying the target repository's ref namespace. If `forkSource` is present without valid
  # repository coordinates, decline explicitly with `:fork_pr_unsupported`!
  defp resolve_azure_source_repo(%{"forkSource" => fork_source}, _target_proj, _target_repo_id)
       when is_map(fork_source) do
    fork_repo_id = get_in(fork_source, ["repository", "id"])

    fork_proj =
      get_in(fork_source, ["repository", "project", "id"]) || get_in(fork_source, ["repository", "project", "name"])

    if is_binary(fork_repo_id) and String.trim(fork_repo_id) != "" and
         is_binary(fork_proj) and String.trim(fork_proj) != "" do
      {:ok, {fork_proj, fork_repo_id}}
    else
      {:error, :fork_pr_unsupported}
    end
  end

  defp resolve_azure_source_repo(_meta, target_proj, target_repo_id), do: {:ok, {target_proj, target_repo_id}}

  # --- GitHub immutable packet builder ---

  defp build_github(request) do
    with {:ok, config} <- github_config(),
         {:ok, meta} <- fetch_github_metadata(request, config),
         :ok <- verify_github_live(meta, request),
         {:ok, compare_json} <- fetch_github_compare_json(request, config),
         :ok <- verify_github_compare(compare_json, request),
         {:ok, raw_diff} <- fetch_github_compare_diff(request, config),
         diff = raw_diff |> Scrub.filter_unified_diff() |> Scrub.scrub_secrets(mode: :diff) |> Scrub.bound_diff(),
         metadata_text = meta |> github_meta_fields() |> Scrub.untrusted_metadata(),
         used = byte_size(diff) + byte_size(metadata_text),
         :ok <- check_budget(used),
         changed = Map.get(compare_json, "files", []),
         window = Enum.take(changed, @max_files),
         {:ok, files, used} <- github_head_blobs(request, config, window, used),
         {:ok, docs, _used} <- github_exportable_docs(request, config, window, used),
         # Re-check live metadata after comparison to guarantee zero tuple drift during build.
         {:ok, meta_after} <- fetch_github_metadata(request, config),
         :ok <- verify_github_live(meta_after, request),
         packet =
           assemble(
             "github",
             request,
             diff,
             files,
             docs,
             metadata_text,
             nil,
             github_truncation_meta(length(changed), length(window), length(files) + length(docs))
           ),
         :ok <- validate_packet_schema(packet) do
      {:ok, packet}
    end
  end

  defp verify_github_live(meta, request) do
    repo_name = get_in(meta, ["base", "repo", "full_name"])
    allow_draft? = allow_draft_prs?()
    live_draft? = Map.get(meta, "draft", false) == true

    cond do
      is_binary(repo_name) and String.downcase(repo_name) != String.downcase(request.repository) ->
        {:error, :invalid_upstream_body}

      get_in(meta, ["head", "sha"]) != request.head_oid ->
        {:error, :head_advanced}

      get_in(meta, ["base", "sha"]) != request.base_oid ->
        {:error, :base_changed}

      Map.get(meta, "state") != "open" ->
        {:error, :pr_not_open}

      live_draft? and not allow_draft? ->
        {:error, :pr_is_draft}

      live_draft? != (request.is_draft == true) ->
        {:error, :head_advanced}

      true ->
        :ok
    end
  end

  defp verify_github_compare(compare, request) when is_map(compare) do
    files = Map.get(compare, "files")
    base_sha = get_in(compare, ["base_commit", "sha"])
    commits = Map.get(compare, "commits")
    last_commit_sha = if is_list(commits) and commits != [], do: List.last(commits)["sha"]

    cond do
      not is_list(files) ->
        {:error, :invalid_upstream_body}

      is_binary(base_sha) and base_sha != request.base_oid ->
        {:error, :base_changed}

      is_binary(last_commit_sha) and last_commit_sha != request.head_oid ->
        {:error, :head_advanced}

      true ->
        :ok
    end
  end

  defp verify_github_compare(_compare, _request), do: {:error, :invalid_upstream_body}

  defp fetch_github_metadata(request, config) do
    url = "#{config.base_url}/repos/#{request.repository}/pulls/#{request.pr_number}"

    case get_json(url, github_headers(config, "application/vnd.github+json")) do
      # R7-P2-01: GitHub returns HTTP 404 for permission-masked private resources, not
      # only deleted PRs. Distinguish ambiguous GitHub 404 from verified absence so a
      # transient auth/scope issue NEVER irreversibly supersedes a valid draft!
      {:error, {:upstream_status, 404}} -> {:error, :github_not_found_or_masked}
      other -> other
    end
  end

  defp fetch_github_compare_json(request, config) do
    url = "#{config.base_url}/repos/#{request.repository}/compare/#{request.base_oid}...#{request.head_oid}"
    get_json(url, github_headers(config, "application/vnd.github+json"))
  end

  defp fetch_github_compare_diff(request, config) do
    url = "#{config.base_url}/repos/#{request.repository}/compare/#{request.base_oid}...#{request.head_oid}"
    get_raw(url, github_headers(config, "application/vnd.github.v3.diff"))
  end

  defp github_head_blobs(request, config, changed, initial_used) do
    changed
    |> Enum.take(@max_files)
    |> Enum.reduce_while({:ok, [], initial_used}, fn entry, {:ok, acc, used} ->
      path = Map.get(entry, "filename")
      prev = Map.get(entry, "previous_filename")

      # P1-10: Use ONE unified `allowed_export_path?(prev, path)` decision for BOTH diff
      # hunks AND blobs so renaming `docs/internal.md -> notes.txt` is blocked from BOTH!
      if not Scrub.allowed_export_path?(prev, path) or Map.get(entry, "status") == "removed" or
           Scrub.doc_path?(path) do
        {:cont, {:ok, acc, used}}
      else
        case github_head_blob(request, config, path) do
          {:ok, nil} ->
            {:cont, {:ok, acc, used}}

          {:ok, blob} ->
            next_used = used + byte_size(blob["content"])

            if next_used > @max_total_bytes do
              {:halt, {:error, :packet_too_large}}
            else
              {:cont, {:ok, [blob | acc], next_used}}
            end

          {:error, reason} ->
            {:halt, {:error, reason}}
        end
      end
    end)
    |> case do
      {:ok, acc, used} -> {:ok, Enum.reverse(acc), used}
      {:error, reason} -> {:error, reason}
    end
  end

  defp github_exportable_docs(request, config, changed, initial_used) do
    changed
    |> Enum.filter(fn entry ->
      path = Map.get(entry, "filename")
      prev = Map.get(entry, "previous_filename")
      Scrub.allowed_export_path?(prev, path) and Scrub.doc_path?(path) and Map.get(entry, "status") != "removed"
    end)
    |> Enum.take(@max_docs)
    |> Enum.reduce_while({:ok, [], initial_used}, fn entry, {:ok, acc, used} ->
      case github_head_blob(request, config, entry["filename"]) do
        {:ok, nil} ->
          {:cont, {:ok, acc, used}}

        {:ok, blob} ->
          next_used = used + byte_size(blob["content"])

          if next_used > @max_total_bytes do
            {:halt, {:error, :packet_too_large}}
          else
            {:cont, {:ok, [%{"path" => blob["path"], "content" => blob["content"]} | acc], next_used}}
          end

        {:error, reason} ->
          {:halt, {:error, reason}}
      end
    end)
    |> case do
      {:ok, acc, used} -> {:ok, Enum.reverse(acc), used}
      {:error, reason} -> {:error, reason}
    end
  end

  defp github_head_blob(request, config, path) do
    encoded_path = URI.encode(path, fn char -> URI.char_unreserved?(char) or char == ?/ end)
    url = "#{config.base_url}/repos/#{request.repository}/contents/#{encoded_path}?ref=#{request.head_oid}"

    with {:ok, payload} <- get_json(url, github_headers(config, "application/vnd.github+json")),
         true <- is_map(payload),
         content when is_binary(content) <- Map.get(payload, "content"),
         {:ok, decoded} <- Base.decode64(content, ignore: :whitespace) do
      Scrub.build_blob_entry(path, decoded)
    else
      false -> {:error, :invalid_upstream_body}
      :error -> {:ok, nil}
      {:error, reason} -> {:error, reason}
    end
  end

  # --- Azure DevOps immutable packet builder ---

  defp build_azure(request) do
    with {:ok, config} <- azure_config(),
         {:ok, meta} <- fetch_azure_metadata(request, config),
         {:ok, live} <- verify_azure_live(meta, request, config),
         {:ok, changed} <- fetch_azure_commit_diff_changes(request, config),
         metadata_text = meta |> azure_meta_fields() |> Scrub.untrusted_metadata(),
         used = byte_size(metadata_text),
         :ok <- check_budget(used),
         window = Enum.take(changed, @max_files),
         {:ok, files, diff_parts, used} <- azure_blobs_and_unified_diff(request, config, window, used),
         diff = diff_parts |> Enum.join("") |> Scrub.scrub_secrets(mode: :diff) |> Scrub.bound_diff(),
         :ok <- check_budget(used + byte_size(diff)),
         {:ok, docs, _used} <- azure_exportable_docs(request, config, window, used + byte_size(diff)),
         {:ok, meta_after} <- fetch_azure_metadata(request, config),
         {:ok, live_after} <- verify_azure_live(meta_after, request, config),
         :ok <- verify_azure_iteration_unchanged(live.iteration_id, live_after.iteration_id),
         packet =
           assemble(
             "azure_devops",
             request,
             diff,
             files,
             docs,
             metadata_text,
             live.iteration_id,
             truncation_meta(length(changed), length(window), length(files) + length(docs))
           ),
         :ok <- validate_packet_schema(packet) do
      {:ok, Map.put(packet, :__iteration_id__, live.iteration_id)}
    end
  end

  defp fetch_azure_metadata(request, config) do
    {org, proj, repo_id} = azure_coords(request, config)

    if org == "" or proj == "" or repo_id == "" do
      {:error, :provider_not_configured}
    else
      url =
        "#{config.base_url}/#{URI.encode_www_form(org)}/#{URI.encode_www_form(proj)}" <>
          "/_apis/git/repositories/#{URI.encode_www_form(repo_id)}/pullrequests/#{request.pr_number}?api-version=7.1"

      case get_json(url, azure_headers(config)) do
        {:error, {:upstream_status, 404}} -> {:error, :pr_not_found}
        other -> other
      end
    end
  end

  defp verify_azure_live(meta, request, config) do
    {org, proj, repo_id} = azure_coords(request, config)
    source_ref = Map.get(meta, "sourceRefName")
    target_ref = Map.get(meta, "targetRefName")
    allow_draft? = allow_draft_prs?()
    live_draft? = Map.get(meta, "isDraft", false) == true

    cond do
      Map.get(meta, "status") != "active" ->
        {:error, :pr_not_open}

      live_draft? and not allow_draft? ->
        {:error, :pr_is_draft}

      live_draft? != (request.is_draft == true) ->
        {:error, :head_advanced}

      not is_binary(source_ref) or not is_binary(target_ref) ->
        {:error, :invalid_upstream_body}

      true ->
        with {:ok, {src_proj, src_repo_id}} <- resolve_azure_source_repo(meta, proj, repo_id),
             {:ok, live_head} <- fetch_azure_ref_oid(org, src_proj, src_repo_id, source_ref, config),
             {:ok, live_base} <- fetch_azure_ref_oid(org, proj, repo_id, target_ref, config),
             {:ok, iter_id} <-
               fetch_azure_latest_iteration(
                 org,
                 proj,
                 repo_id,
                 request.pr_number,
                 request.base_oid,
                 request.head_oid,
                 config
               ) do
          cond do
            live_head != request.head_oid ->
              {:error, :head_advanced}

            live_base != request.base_oid ->
              {:error, :base_changed}

            is_integer(request.reviewed_iteration_id) and iter_id != request.reviewed_iteration_id ->
              {:error, :head_advanced}

            true ->
              {:ok, %{base_oid: live_base, head_oid: live_head, iteration_id: iter_id}}
          end
        end
    end
  end

  defp verify_azure_iteration_unchanged(before_id, after_id) when before_id == after_id, do: :ok
  defp verify_azure_iteration_unchanged(_before_id, _after_id), do: {:error, :head_advanced}

  defp fetch_azure_ref_oid(org, proj, repo_id, full_ref, config) do
    filter = String.trim_leading(full_ref, "refs/")

    url =
      "#{config.base_url}/#{URI.encode_www_form(org)}/#{URI.encode_www_form(proj)}" <>
        "/_apis/git/repositories/#{URI.encode_www_form(repo_id)}/refs?filter=#{URI.encode_www_form(filter)}&api-version=7.1"

    case get_json(url, azure_headers(config)) do
      {:ok, %{"value" => refs}} when is_list(refs) ->
        case Enum.find(refs, &(&1["name"] == full_ref)) do
          %{"objectId" => oid} when is_binary(oid) -> {:ok, oid}
          nil -> {:error, :source_ref_missing}
          _other -> {:error, :invalid_upstream_body}
        end

      {:error, reason} ->
        {:error, reason}

      _other ->
        {:error, :invalid_upstream_body}
    end
  end

  defp fetch_azure_latest_iteration(org, proj, repo_id, pr_number, expected_base_oid, expected_head_oid, config) do
    url =
      "#{config.base_url}/#{URI.encode_www_form(org)}/#{URI.encode_www_form(proj)}" <>
        "/_apis/git/repositories/#{URI.encode_www_form(repo_id)}/pullRequests/#{pr_number}/iterations?api-version=7.1"

    case get_json(url, azure_headers(config)) do
      {:ok, %{"value" => iters}} when is_list(iters) and iters != [] ->
        latest = List.last(iters)
        iter_id = Map.get(latest, "id")
        source_sha = get_in(latest, ["sourceRefCommit", "commitId"])
        target_sha = get_in(latest, ["targetRefCommit", "commitId"])

        cond do
          not (is_integer(iter_id) and iter_id >= 1) -> {:error, :invalid_upstream_body}
          not is_binary(source_sha) or not is_binary(target_sha) -> {:error, :invalid_upstream_body}
          source_sha != expected_head_oid -> {:error, :head_advanced}
          target_sha != expected_base_oid -> {:error, :base_changed}
          true -> {:ok, iter_id}
        end

      {:error, reason} ->
        {:error, reason}

      _other ->
        {:error, :invalid_upstream_body}
    end
  end

  # P1-09: Query changed files directly between the pinned target (base_oid) and source
  # (head_oid) commits via Azure Git Diffs API, paginating with `$top`/`$skip` and failing
  # closed (`:diff_truncated`) if `allChangesIncluded` is false or page budget is exceeded.
  defp fetch_azure_commit_diff_changes(request, config) do
    {org, proj, repo_id} = azure_coords(request, config)
    fetch_azure_diff_pages(org, proj, repo_id, request.base_oid, request.head_oid, config, 0, 0, [])
  end

  defp fetch_azure_diff_pages(_org, _proj, _repo_id, _base, _head, _config, page, _skip, _acc)
       when page >= @azure_diff_max_pages do
    {:error, :diff_truncated}
  end

  defp fetch_azure_diff_pages(org, proj, repo_id, base_oid, head_oid, config, page, skip, acc) do
    url =
      "#{config.base_url}/#{URI.encode_www_form(org)}/#{URI.encode_www_form(proj)}" <>
        "/_apis/git/repositories/#{URI.encode_www_form(repo_id)}/diffs/commits" <>
        "?baseVersion=#{base_oid}&baseVersionType=commit" <>
        "&targetVersion=#{head_oid}&targetVersionType=commit" <>
        "&$top=#{@azure_diff_page_size}&$skip=#{skip}&api-version=7.1"

    with {:ok, payload} when is_map(payload) <- get_json(url, azure_headers(config)) do
      entries = Map.get(payload, "changes") || Map.get(payload, "changeEntries")
      all_included = Map.get(payload, "allChangesIncluded")

      if is_list(entries) do
        file_entries = Enum.reject(entries, &(get_in(&1, ["item", "isFolder"]) == true))
        next_acc = Enum.reverse(file_entries, acc)

        cond do
          all_included == true ->
            {:ok, Enum.reverse(next_acc)}

          all_included == false and entries == [] ->
            {:error, :diff_truncated}

          all_included == false or length(entries) >= @azure_diff_page_size ->
            fetch_azure_diff_pages(
              org,
              proj,
              repo_id,
              base_oid,
              head_oid,
              config,
              page + 1,
              skip + length(entries),
              next_acc
            )

          true ->
            {:ok, Enum.reverse(next_acc)}
        end
      else
        {:error, :invalid_upstream_body}
      end
    end
  end

  # P1-09: Fetch BOTH immutable base_oid and head_oid blobs (including deleted files!) and
  # compute an actual bounded unified diff between base and head rather than emitting a
  # head-only pseudo-diff that drops deletions.
  defp azure_blobs_and_unified_diff(request, config, changed, initial_used) do
    changed
    |> Enum.take(@max_files)
    |> Enum.reduce_while({:ok, [], [], initial_used}, fn entry, {:ok, acc, diffs, used} ->
      path = entry |> get_in(["item", "path"]) |> normalize_azure_path()
      prev = entry |> Map.get("originalPath") |> normalize_azure_path()
      change_type = entry |> Map.get("changeType", "") |> to_string() |> String.downcase()

      if Scrub.allowed_export_path?(prev, path) do
        base_path = if is_binary(prev) and prev != "", do: prev, else: path
        is_add? = String.contains?(change_type, "add") and not String.contains?(change_type, "edit")
        is_delete? = String.contains?(change_type, "delete")

        with {:ok, base_side} <- fetch_azure_blob_if(not is_add?, request, config, base_path, request.base_oid),
             {:ok, head_side} <- fetch_azure_blob_if(not is_delete?, request, config, path, request.head_oid) do
          # P1-09: Distinguish absent-by-change-type (`:absent`) from present-but-unrepresentable
          # (`{:omitted, reason}`) so oversized/binary 200 blobs NEVER become `/dev/null`!
          hunk = Scrub.build_typed_diff_section(base_path, path, base_side, head_side)

          next_files =
            case head_side do
              {:text, head_text} when not is_delete? ->
                if Scrub.doc_path?(path) do
                  acc
                else
                  case Scrub.build_blob_entry(path, head_text) do
                    {:ok, nil} -> acc
                    {:ok, blob} -> [blob | acc]
                  end
                end

              _other ->
                acc
            end

          added_bytes =
            byte_size(hunk) +
              if(length(next_files) > length(acc), do: byte_size(hd(next_files)["content"]), else: 0)

          if used + added_bytes > @max_total_bytes do
            {:halt, {:error, :packet_too_large}}
          else
            {:cont, {:ok, next_files, [hunk | diffs], used + added_bytes}}
          end
        else
          {:error, reason} -> {:halt, {:error, reason}}
        end
      else
        {:cont, {:ok, acc, diffs, used}}
      end
    end)
    |> case do
      {:ok, acc, diffs, used} -> {:ok, Enum.reverse(acc), Enum.reverse(diffs), used}
      {:error, reason} -> {:error, reason}
    end
  end

  defp fetch_azure_blob_if(false, _request, _config, _path, _oid), do: {:ok, :absent}

  # P1-09: Distinguish expected absent side by changeType (is_add? -> false for base,
  # is_delete? -> false for head) from an unexpected HTTP 404 on a REQUIRED pinned blob!
  # Fail closed on unexpected 404 for edits/existing sides instead of substituting nil.
  defp fetch_azure_blob_if(true, request, config, path, oid) do
    case azure_blob_at_commit(request, config, path, oid) do
      {:ok, body} ->
        cond do
          byte_size(body) > @max_file_bytes -> {:ok, {:omitted, "oversized"}}
          not String.valid?(body) or String.contains?(body, <<0>>) -> {:ok, {:omitted, "binary"}}
          true -> {:ok, {:text, body}}
        end

      {:error, reason} ->
        {:error, reason}
    end
  end

  defp azure_exportable_docs(request, config, changed, initial_used) do
    changed
    |> Enum.filter(fn entry ->
      path = entry |> get_in(["item", "path"]) |> normalize_azure_path()
      prev = entry |> Map.get("originalPath") |> normalize_azure_path()
      Scrub.allowed_export_path?(prev, path) and Scrub.doc_path?(path) and to_string(entry["changeType"]) != "delete"
    end)
    |> Enum.take(@max_docs)
    |> Enum.reduce_while({:ok, [], initial_used}, fn entry, {:ok, acc, used} ->
      path = entry |> get_in(["item", "path"]) |> normalize_azure_path()

      case azure_head_blob(request, config, path) do
        {:ok, nil} ->
          {:cont, {:ok, acc, used}}

        {:ok, blob} ->
          next_used = used + byte_size(blob["content"])

          if next_used > @max_total_bytes do
            {:halt, {:error, :packet_too_large}}
          else
            {:cont, {:ok, [%{"path" => blob["path"], "content" => blob["content"]} | acc], next_used}}
          end

        {:error, reason} ->
          {:halt, {:error, reason}}
      end
    end)
    |> case do
      {:ok, acc, used} -> {:ok, Enum.reverse(acc), used}
      {:error, reason} -> {:error, reason}
    end
  end

  defp azure_head_blob(request, config, path) do
    case azure_blob_at_commit(request, config, path, request.head_oid) do
      {:ok, body} -> Scrub.build_blob_entry(path, body)
      {:error, reason} -> {:error, reason}
    end
  end

  # P1-09: Azure Items Get with `includeContent=true` supports both JSON `{content: ...}`
  # envelopes (`application/json`) AND raw content responses (`text/plain`,
  # `application/octet-stream`, etc.). Decode cleanly based on response `content-type`!
  defp azure_blob_at_commit(request, config, path, commit_oid) do
    {org, proj, repo_id} = azure_coords(request, config)

    url =
      "#{config.base_url}/#{URI.encode_www_form(org)}/#{URI.encode_www_form(proj)}" <>
        "/_apis/git/repositories/#{URI.encode_www_form(repo_id)}/items?path=#{URI.encode_www_form("/" <> path)}" <>
        "&versionDescriptor.version=#{commit_oid}&versionDescriptor.versionType=commit&includeContent=true&api-version=7.1"

    case get_raw_with_headers(url, azure_headers(config)) do
      {:ok, body, headers} ->
        if json_content_type?(headers) do
          with {:ok, payload} when is_map(payload) <- Http.strict_json_decode(body),
               content when is_binary(content) <- Map.get(payload, "content") do
            {:ok, content}
          else
            _other -> {:error, :invalid_upstream_body}
          end
        else
          {:ok, body}
        end

      {:error, reason} ->
        {:error, reason}
    end
  end

  # --- Shared filtering, framing, bounds, and schema validation ---

  # P1-09: Report accurate `included_files` (actual files+docs included AFTER path/consent/blob
  # filtering), plus `scanned_files`, `total_changed_files`, and `files_truncated: true` when capped!
  # GitHub Compare caps its returned `files` array at 300 entries; when `total >= 300`,
  # represent the provider-bounded total honestly via `total_changed_files_unknown: true`
  # instead of asserting `300` as the exact PR file count!
  defp github_truncation_meta(total, scanned, included) when total >= @github_compare_cap do
    %{
      "files_truncated" => true,
      "total_changed_files_unknown" => true,
      "scanned_files" => scanned,
      "included_files" => included
    }
  end

  defp github_truncation_meta(total, scanned, included), do: truncation_meta(total, scanned, included)

  defp truncation_meta(total, scanned, included) when total > scanned do
    %{
      "files_truncated" => true,
      "total_changed_files" => total,
      "scanned_files" => scanned,
      "included_files" => included
    }
  end

  defp truncation_meta(_total, _scanned, _included), do: %{}

  defp assemble(provider, request, diff, files, docs, metadata_text, _iteration_id, extra) do
    Map.merge(
      %{
        "schema_version" => "symmetry.v2.pr_review_packet",
        "packet_id" => Ecto.UUID.generate(),
        "provider" => provider,
        "repository" => request.repository,
        "pr_number" => request.pr_number,
        "base_oid" => request.base_oid,
        "head_oid" => request.head_oid,
        "is_draft" => request.is_draft == true,
        "trigger_policy_rev" => request.trigger_policy_rev,
        "diff" => diff,
        "files" => files,
        "docs" => docs,
        "untrusted_metadata" => metadata_text
      },
      extra
    )
  end

  defp validate_packet_schema(packet) do
    case Contracts.validate("pr-review-packet", packet, Settings.contracts_dir()) do
      :ok -> :ok
      {:error, _code, _msg} -> {:error, :schema_invalid}
    end
  end

  defp allow_draft_prs? do
    :symmetry_control
    |> Application.get_env(:pr_review, [])
    |> Keyword.get(:allow_draft_prs, false) == true
  end

  defp github_meta_fields(meta) do
    %{
      repository: Map.get(meta, "html_url") || Map.get(meta, "url") || "",
      author: get_in(meta, ["user", "login"]) || "",
      title: Map.get(meta, "title") || "",
      body: Map.get(meta, "body") || ""
    }
  end

  defp azure_meta_fields(meta) do
    %{
      repository: Map.get(meta, "url") || "",
      author: get_in(meta, ["createdBy", "uniqueName"]) || get_in(meta, ["createdBy", "id"]) || "",
      title: Map.get(meta, "title") || "",
      body: Map.get(meta, "description") || ""
    }
  end

  defp check_budget(used) when used > @max_total_bytes, do: {:error, :packet_too_large}
  defp check_budget(_used), do: :ok

  defp normalize_azure_path(nil), do: nil
  defp normalize_azure_path(path) when is_binary(path), do: String.trim_leading(path, "/")

  defp azure_coords(request, config) do
    org = Map.get(request, :organization) || Map.get(config, :organization) || ""
    proj = Map.get(request, :project_name) || Map.get(request, :project) || Map.get(config, :project) || ""
    repo_id = Map.get(request, :repository_external_id) || ""
    {to_string(org), to_string(proj), to_string(repo_id)}
  end

  defp github_config do
    config =
      :symmetry_control
      |> Application.get_env(:pr_review, [])
      |> Keyword.get(:providers, %{})
      |> Map.get(:github, %{})

    base_url = Map.get(config, :base_url, "https://api.github.com")
    token = Map.get(config, :token)

    if is_binary(token) and String.trim(token) != "" and valid_http_url?(base_url) do
      {:ok, %{base_url: String.trim_trailing(base_url, "/"), token: token}}
    else
      {:error, :provider_not_configured}
    end
  end

  defp azure_config do
    config =
      :symmetry_control
      |> Application.get_env(:pr_review, [])
      |> Keyword.get(:providers, %{})
      |> Map.get(:azure_devops, %{})

    base_url = Map.get(config, :base_url, "https://dev.azure.com")
    token = Map.get(config, :token)

    if is_binary(token) and String.trim(token) != "" and valid_http_url?(base_url) do
      {:ok,
       %{
         base_url: String.trim_trailing(base_url, "/"),
         token: token,
         organization: Map.get(config, :organization),
         project: Map.get(config, :project)
       }}
    else
      {:error, :provider_not_configured}
    end
  end

  defp valid_http_url?(url) when is_binary(url) do
    case URI.parse(url) do
      %URI{scheme: scheme, host: host} when scheme in ["http", "https"] and is_binary(host) and host != "" -> true
      _other -> false
    end
  end

  defp valid_http_url?(_url), do: false

  defp github_headers(config, accept) do
    [{"authorization", "Bearer " <> config.token}, {"accept", accept}]
  end

  defp azure_headers(config) do
    encoded = Base.encode64(":" <> config.token)
    [{"authorization", "Basic " <> encoded}, {"accept", "application/json"}]
  end

  defp get_json(url, headers) do
    with {:ok, body} <- get_raw(url, headers),
         {:ok, decoded} <- Http.strict_json_decode(body) do
      {:ok, decoded}
    else
      {:error, :invalid_json} -> {:error, :invalid_upstream_body}
      {:error, reason} -> {:error, reason}
    end
  end

  defp get_raw(url, headers) do
    case Http.request(method: :get, url: url, headers: headers, max_bytes: @max_http_bytes, receive_timeout: 30_000) do
      {:ok, body} -> {:ok, body}
      {:error, :response_too_large} -> {:error, :upstream_too_large}
      {:error, {:http_status, status}} -> {:error, {:upstream_status, status}}
      {:error, {:transport, reason}} -> {:error, {:upstream_transport, reason}}
    end
  end

  defp get_raw_with_headers(url, headers) do
    case Http.request_with_headers(
           method: :get,
           url: url,
           headers: headers,
           max_bytes: @max_http_bytes,
           receive_timeout: 30_000
         ) do
      {:ok, body, resp_headers} -> {:ok, body, resp_headers}
      {:error, :response_too_large} -> {:error, :upstream_too_large}
      {:error, {:http_status, status}} -> {:error, {:upstream_status, status}}
      {:error, {:transport, reason}} -> {:error, {:upstream_transport, reason}}
    end
  end

  defp json_content_type?(headers) when is_map(headers) do
    ct =
      headers
      |> Enum.find_value("", fn {k, v} ->
        if String.downcase(to_string(k)) == "content-type" do
          case v do
            [first | _] -> to_string(first)
            other -> to_string(other)
          end
        end
      end)
      |> String.downcase()

    String.contains?(ct, "application/json") or String.contains?(ct, "+json")
  end

  defp json_content_type?(_headers), do: false
end
