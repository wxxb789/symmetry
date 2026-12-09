defmodule SymmetryControl.Archive.Dreaming.Model do
  @moduledoc """
  Deterministic seam for the Dreaming consolidation model.

  CI exercises this behaviour with a stub fixture; no billable model call is
  required. The returned proposal is validated and cited by the commit path, so
  a malformed model response can never write memory.
  """

  @callback propose(map()) :: {:ok, map()} | {:error, term()}
end
