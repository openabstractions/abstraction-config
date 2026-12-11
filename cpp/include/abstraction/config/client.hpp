#pragma once
#include <abstraction/config/rec.h>
#include <abstraction/ipc/frame.hpp>
#include <optional>
namespace abstraction::config {
// Read-only capability client. Never reads configuration files or starts a provider.
// Resolve a reader or deliberately supply its endpoint before constructing it.
class Client {
public:
 explicit Client(std::string endpoint):endpoint_(std::move(endpoint)){}
 // Explicit operation scope; copies retain the same absolute deadline.
 Client(std::string endpoint, ipc::Deadline deadline):endpoint_(std::move(endpoint)),deadline_(deadline){}
 // The effective snapshot with the caller's explicit run overrides.
 Snapshot read(const RunOverrides& overrides)const {
  auto transport=deadline_?ipc::FrameTransport(endpoint_,*deadline_,ipc::kDefaultMaxFrame)
                          :ipc::FrameTransport(endpoint_,2000,ipc::kDefaultMaxFrame);
  transport = transport.with_cancellation(cancellation_).with_server_expectation(server_);
  ConfigReaderClient<ipc::FrameTransport> client(transport);
  return client.read(overrides);
 }
 Client with_server_expectation(std::optional<ipc::ServerExpectation> server) const {auto copy=*this;copy.server_=std::move(server);return copy;}
 Client with_cancellation(ipc::CancellationToken token) const {
  auto scoped = *this;
  scoped.cancellation_ = std::move(token);
  return scoped;
 }
private:
 std::string endpoint_;
 std::optional<ipc::Deadline> deadline_;
 ipc::CancellationToken cancellation_;
 std::optional<ipc::ServerExpectation> server_;
};
}
