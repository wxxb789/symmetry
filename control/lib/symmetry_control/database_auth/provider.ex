defmodule SymmetryControl.DatabaseAuth.Provider do
  @moduledoc false

  @callback fetch(auth :: map(), connection :: keyword()) ::
              {:ok, %{token: binary(), expires_at: integer() | nil}} | {:error, String.t()}
end
