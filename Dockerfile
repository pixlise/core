# Licensed to NASA JPL under one or more contributor
# license agreements. See the NOTICE file distributed with
# this work for additional information regarding copyright
# ownership. NASA JPL licenses this file to you under
# the Apache License, Version 2.0 (the "License"); you may
# not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     http:#www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing,
# software distributed under the License is distributed on an
# "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY
# KIND, either express or implied.  See the License for the
# specific language governing permissions and limitations
# under the License.

FROM golang:1.27.5-alpine AS builder

##################################################################################################################
# Note that we are now building differently - we start with binaries in _out, so the following is not used:

# ARG VERSION
# ARG GITHUB_SHA

# RUN apk add --no-cache ca-certificates libc6-compat wget make bash build-base pkgconfig vips-dev
#
# COPY . /build
# ENV CGO_ENABLED=1
# ENV BUILD_VERSION=${VERSION}
# ENV GITHUB_SHA=${GITHUB_SHA}
#
# RUN cd /build && ./genvips.sh
# RUN cd /build && make build-linux-api

##################################################################################################################

# Instead, we just copy the out path
#RUN pwd && ls -al . && ls -al ./bin && ls -al ./src
#COPY ./_out/pixlise-api-linux /build
COPY --from=build-outputs . /build/_out/
COPY --from=other-files . /build/_out/
#RUN ls -al /build



FROM alpine:latest

RUN apk --no-cache add ca-certificates libc6-compat wget
WORKDIR /root

# Copy the Pre-built binary file from the previous stage
COPY --from=builder /build/_out/pixlise-api-linux ./

COPY --from=builder /build/_out/BGT ./
COPY --from=builder /build/_out/Geometry_PIXL_EM_Landing_25Jan2021.csv ./
COPY --from=builder /build/_out/global-bundle.pem ./

#COPY prebuilt-binaries/beam-tool/BGT ./
#COPY prebuilt-binaries/beam-tool/Geometry_PIXL_EM_Landing_25Jan2021.csv ./

RUN apk add --no-cache vips-dev

#RUN chmod +x ./pixlise-api-linux && wget https://truststore.pki.rds.amazonaws.com/global/global-bundle.pem -O global-bundle.pem
RUN chmod +x ./pixlise-api-linux
RUN chmod +x ./BGT

# Expose port 8080 to the outside world
EXPOSE 8080

# Command to run the executable
ENTRYPOINT ["./pixlise-api-linux"]
