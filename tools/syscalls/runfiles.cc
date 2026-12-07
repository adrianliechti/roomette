// SPDX-License-Identifier: MIT
//
// RunfilePath for gVisor's system call tests outside Bazel, in place of
// test/util/test_util_runfiles.cc: the programs that a test runs are under
// $TEST_SRCDIR, at their path in gVisor's tree, where run.py puts them.

#include <cstdlib>
#include <string>

#include "test/util/test_util.h"

namespace gvisor {
namespace testing {

std::string RunfilePath(std::string path) {
  const char* dir = std::getenv("TEST_SRCDIR");
  return std::string(dir != nullptr && *dir != '\0' ? dir : "/tests") + "/" + path;
}

}  // namespace testing
}  // namespace gvisor
