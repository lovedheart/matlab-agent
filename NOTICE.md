ATTRIBUTION & NOTICES
=====================

This project mimics the MATLAB MCP Core Server (https://github.com/matlab/matlab-mcp-server)
and vendors code from it.

Vendored assets — assets/matlabfiles/+matlab_mcp/
  Source: matlab-mcp-server, tag v0.15.0 (commit d1ae560)
  Path:   internal/adaptors/matlabmanager/matlabservices/services/localmatlabsession/
          directory/matlabfiles/assets/+matlab_mcp/
  Files:  initializeMCP.m, mcpEval.m, getOrStashExceptions.m
  License: BSD-style, Copyright 2025-2026 The MathWorks, Inc. (headers retained)

Protocol shapes — internal/connector/protocol.go
  Derived from the same tag's embeddedconnector connector.go/client.go.

Wire protocol compatibility with the MathWorks products above is intentional;
no MathWorks binaries or licensed MATLAB code are redistributed here beyond the
BSD-licensed files above.
