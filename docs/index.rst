.. toctree::
   :maxdepth: 2
   :caption: Getting Started
   :hidden:

   getting-started/index
   getting-started/installation
   getting-started/first-config
   getting-started/github-side
   getting-started/first-job
   getting-started/next-steps

.. toctree::
   :maxdepth: 2
   :caption: Concepts
   :hidden:

   concepts/how-it-works
   concepts/tiers-and-capacity
   concepts/trust-and-isolation
   concepts/sites-and-storage
   concepts/identity-and-security
   concepts/security-overview
   concepts/state-and-controllers

.. toctree::
   :maxdepth: 2
   :caption: Deploying
   :hidden:

   deploying/choose-a-shape
   deploying/single-host-docker
   deploying/linux-firecracker-host
   deploying/mac-tart
   deploying/aws-ec2
   deploying/aws-codebuild
   deploying/hybrid-owned-hardware
   deploying/postgres-and-active-passive
   deploying/efs-homes
   deploying/reaching-hosts
   deploying/many-deployments
   deploying/converging-from-ci

.. toctree::
   :maxdepth: 2
   :caption: Operating
   :hidden:

   operating/status-and-leases
   operating/metrics
   operating/alerts
   operating/edge
   operating/applications
   operating/browsers
   operating/attaching
   operating/workspaces
   operating/measurement-validation
   operating/nodes
   operating/root-pool
   operating/bare-metal-pool
   operating/guest-images
   operating/build-caches
   operating/actions-cache
   operating/egress
   operating/credential-homes
   operating/workspaces-app
   operating/sealing
   operating/compatibility
   operating/upgrades
   operating/backup-restore-recover
   operating/draining-and-stopping
   operating/ca-rotation
   operating/troubleshooting

.. toctree::
   :maxdepth: 2
   :caption: Reference
   :hidden:

   reference/cli
   reference/configuration
   reference/usage-export
   reference/status
   reference/reference-hardware
   reference/action-versioning
   reference/upstream-references
   reference/decisions/index
   reference/records/index
   GitHub <https://github.com/billet-dev/billet>
   API Docs <https://pkg.go.dev/github.com/junioryono/billet>
   Changelog <https://github.com/billet-dev/billet/releases>

billet
======

**Fast GitHub Actions runners on machines you own, with the cloud as fallback and caches beside the jobs.**

billet runs your GitHub Actions jobs on machines you control: a Linux server, a Mac mini, or bare metal or a cloud host you rent, with your own AWS account taking what they cannot. On Firecracker, tart and EC2 each job runs in a fresh VM, on Firecracker hosts and EC2 its caches are served from storage at the same site, and one ``runs-on`` label fills your machines first and spills the rest to EC2. It is open source and one static binary, and nothing is hosted: the control plane talks to GitHub over an outbound long-poll, so GitHub never connects to you, and a single-box deployment accepts no connection from outside the machine.

.. code-block:: bash

   curl -fsSL https://raw.githubusercontent.com/billet-dev/billet/main/scripts/install.sh | sh
   billet init --org your-org --accept-shared-kernel --config ~/billet.yaml   # or --repository you/repo
   billet github-app create --org your-org --config ~/billet.yaml
   billet check --config ~/billet.yaml
   billet server --config ~/billet.yaml   # and, in a second terminal:
   billet node --config ~/billet.yaml

Then change one line in a workflow, and its pushes and pull requests run on your machine:

.. code-block:: yaml

   jobs:
     build:
       runs-on: billet-2vcpu-ubuntu-2404   # was: ubuntu-latest

Where to start
--------------

- **New here?** `Get started <getting-started/index.html>`_ takes one Linux machine from nothing to a job in fifteen minutes.
- **Choosing a deployment?** `Choose a shape <deploying/choose-a-shape.html>`_ compares a single host, a Firecracker server, a Mac, AWS, and a hybrid of owned hardware with cloud fallback.
- **Running one already?** The pages under Operating cover status, nodes, images, upgrades, backup and recovery, drains, and CA rotation.
- **Looking something up?** `CLI <reference/cli.html>`_, `Configuration <reference/configuration.html>`_, `What is proven <reference/status.html>`_, and the architecture `decisions <reference/decisions/index.html>`_ and acceptance `records <reference/records/index.html>`_.

Status
------

billet is **pre-alpha**. Jobs run end to end through the Docker, Firecracker, Tart, EC2 and CodeBuild backends, and the same ``runs-on`` label has failed over from owned hardware to EC2 against real GitHub and AWS infrastructure. Do not point release or deploy pipelines at it yet. `What is proven <reference/status.html>`_ says exactly what has run for real, by backend, with dates.

License
-------

Apache-2.0 (`LICENSE <https://github.com/billet-dev/billet/blob/main/LICENSE>`_), except the ``ee/`` directory, which is under `the billet Enterprise License <https://github.com/billet-dev/billet/blob/main/ee/LICENSE>`_: free to read, and to modify and run to develop, test or evaluate it, with any other use (running it in your own CI included) needing a subscription. Nothing outside ``ee/`` depends on it. The licenses cover the code, not the name: `TRADEMARKS.md <https://github.com/billet-dev/billet/blob/main/TRADEMARKS.md>`_ says how forks, packages and services may use "billet".
